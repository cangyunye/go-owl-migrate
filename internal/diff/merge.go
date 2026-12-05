package diff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// ErrPartial is returned when at least one table failed while the others
// completed; the summaries still carry every table's outcome.
var ErrPartial = errors.New("one or more tables failed to compare")

// countTimeout bounds the COUNT(*) of keyless tables.
const countTimeout = 60 * time.Second

// Engine compares the tables of a plan and records the outcome in a Store.
type Engine struct {
	cfg   Config
	store *Store
	log   *zap.Logger
}

// NewEngine builds an engine with the documented defaults applied.
func NewEngine(cfg Config, store *Store) *Engine {
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 2000
	}
	if cfg.MaxBatchBytes <= 0 {
		cfg.MaxBatchBytes = 64 << 20
	}
	if cfg.MaxWorkers <= 0 {
		cfg.MaxWorkers = 4
	}
	if cfg.MaxDiffRowsPerTable < 0 {
		cfg.MaxDiffRowsPerTable = 0
	}
	if cfg.PreviewBytes <= 0 {
		cfg.PreviewBytes = 256
	}
	if cfg.Logger == nil {
		cfg.Logger = zap.NewNop()
	}
	return &Engine{cfg: cfg, store: store, log: cfg.Logger}
}

// structuralIssue reports whether a schema issue is a real definition
// difference (as opposed to an informational note about the run).
func structuralIssue(is SchemaIssue) bool {
	switch is.Kind {
	case IssueColumnOnlyLeft, IssueColumnOnlyRight, IssueColumnType, IssueColumnNullable,
		IssueColumnDefault, IssueCharset, IssueIndexDifferent, IssueKeyDifferent:
		return true
	}
	return false
}

// PlanFingerprint identifies the comparison settings that must not change
// between a run and its resume (normalization, ignored columns, filters and
// each table's key and compared columns).
func PlanFingerprint(cfg Config, plan []TablePlan) string {
	var parts []string
	n := cfg.Normalize
	parts = append(parts,
		fmt.Sprintf("n:%s/%t/%t/%g", n.TimePrecision, n.TrimCharSpaces, n.JSONSemantic, n.FloatEpsilon),
		"ignore:"+strings.Join(cfg.IgnoreColumns, ","))
	var filters []string
	for k, v := range cfg.Filters {
		filters = append(filters, k+"="+v)
	}
	sort.Strings(filters)
	parts = append(parts, filters...)
	for i := range plan {
		var cols []string
		for _, c := range plan[i].Columns {
			cols = append(cols, c.Name)
		}
		parts = append(parts, fmt.Sprintf("%s|key=%s|cols=%s", plan[i].TableKey, strings.Join(plan[i].KeyColumns, ","), strings.Join(cols, ",")))
	}
	return fingerprint(parts)
}

// CompareAll compares every table of the plan. Tables are processed by a
// bounded worker pool and each outcome is persisted as soon as it is known,
// so an interrupted run can resume from the stored cursors.
//
// resume keeps the counters, stored differences and cursor of tables whose
// previous run ended as INTERRUPTED — only when the settings fingerprint is
// unchanged. Everything else starts from scratch.
func (e *Engine) CompareAll(ctx context.Context, l, r *Endpoint, plan []TablePlan, resume bool) ([]TableSummary, error) {
	if len(plan) == 0 {
		return nil, nil
	}
	storeCtx := context.WithoutCancel(ctx)
	summaries := make([]TableSummary, len(plan))
	var todo []int
	for i := range plan {
		tp := &plan[i]
		s := TableSummary{
			TableKey: tp.TableKey, Status: tp.Status, SchemaIssues: tp.Issues,
			KeyColumns: tp.KeyColumns, KeyColumnsRight: tp.KeyColumnsRight, KeySource: tp.KeySource,
		}
		if tp.Left != nil {
			s.LeftTable = tp.Left.TableSchema + "." + tp.Left.TableName
		}
		if tp.Right != nil {
			s.RightTable = tp.Right.TableSchema + "." + tp.Right.TableName
		}
		for _, c := range tp.Columns {
			s.ComparedColumns = append(s.ComparedColumns, c.Name)
		}
		switch {
		case !tp.NoDataCompare:
			s.Status = StatusPending
			s.Columns = selectColumns(tp, l.Mapper, r.Mapper)
			todo = append(todo, i)
		case tp.Status == StatusNoKey:
			todo = append(todo, i) // keyless: row counts only
		}
		summaries[i] = s
	}

	resumable := make(map[string]bool, len(todo))
	if resume {
		if meta, err := e.store.Meta(storeCtx); err == nil && meta["fingerprint"] == PlanFingerprint(e.cfg, plan) {
			for _, i := range todo {
				prev, err := e.store.GetTable(storeCtx, plan[i].TableKey)
				if err == nil && prev.Status == StatusInterrupted {
					resumable[plan[i].TableKey] = true
				}
			}
		}
	}
	// Every planned table gets a record (structure-only ones too, so the
	// report lists them); only the resumable ones keep their previous record.
	var fresh []TableSummary
	for i := range plan {
		if !resumable[plan[i].TableKey] {
			fresh = append(fresh, summaries[i])
		}
	}
	if err := e.store.PutTables(storeCtx, fresh); err != nil {
		return nil, err
	}
	norm, _ := json.Marshal(e.cfg.Normalize)
	// The normalization rules travel with the run: the sync stage must
	// recompute row fingerprints exactly as the compare did.
	if err := e.store.SetMeta(storeCtx, map[string]string{
		"fingerprint": PlanFingerprint(e.cfg, plan),
		"normalize":   string(norm),
	}); err != nil {
		return nil, err
	}

	jobs := make(chan int)
	errs := make([]error, len(plan))
	var wg sync.WaitGroup
	for w := 0; w < min(e.cfg.MaxWorkers, len(todo)); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				var (
					s   TableSummary
					err error
				)
				if plan[i].NoDataCompare {
					s, err = e.countOnly(ctx, l, r, &plan[i])
				} else {
					s, err = e.compareTable(ctx, l, r, &plan[i])
				}
				summaries[i] = s
				errs[i] = err
			}
		}()
	}
	for _, i := range todo {
		select {
		case jobs <- i:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()

	if ctx.Err() != nil {
		// Tables that never started stay resumable.
		for _, i := range todo {
			if summaries[i].Status == StatusPending {
				summaries[i].Status = StatusInterrupted
				_ = e.store.UpdateTable(storeCtx, &summaries[i])
			}
		}
		return summaries, ctx.Err()
	}
	for _, err := range errs {
		if err != nil {
			return summaries, ErrPartial
		}
	}
	return summaries, nil
}

// countOnly records the row counts of a table that has no usable compare key.
func (e *Engine) countOnly(ctx context.Context, l, r *Endpoint, tp *TablePlan) (TableSummary, error) {
	s := TableSummary{
		TableKey: tp.TableKey, Status: tp.Status, SchemaIssues: tp.Issues, KeySource: tp.KeySource,
		LeftTable:  tp.Left.TableSchema + "." + tp.Left.TableName,
		RightTable: tp.Right.TableSchema + "." + tp.Right.TableName,
	}
	for _, c := range tp.Columns {
		s.ComparedColumns = append(s.ComparedColumns, c.Name)
	}
	filter, err := e.tableFilter(tp.Left.TableSchema, tp.Left.TableName)
	if err != nil {
		s.Error = err.Error()
		_ = e.store.UpdateTable(context.WithoutCancel(ctx), &s)
		return s, err
	}
	count := func(ep *Endpoint, schema, table string) (int64, error) {
		cctx, cancel := context.WithTimeout(ctx, countTimeout)
		defer cancel()
		ref := &tableRef{from: ep.qualifiedName(schema, table), filter: filter}
		var n int64
		err := ep.DB.QueryRowContext(cctx, ep.countQuery(ref)).Scan(&n)
		return n, err
	}
	if n, err := count(l, tp.Left.TableSchema, tp.Left.TableName); err == nil {
		s.LeftRows = n
	} else {
		s.Warnings = append(s.Warnings, "left COUNT(*) failed: "+err.Error())
	}
	if n, err := count(r, tp.Right.TableSchema, tp.Right.TableName); err == nil {
		s.RightRows = n
	} else {
		s.Warnings = append(s.Warnings, "right COUNT(*) failed: "+err.Error())
	}
	_ = e.store.UpdateTable(context.WithoutCancel(ctx), &s)
	return s, nil
}
