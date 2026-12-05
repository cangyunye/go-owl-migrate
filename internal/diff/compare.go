package diff

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/cangyunye/go-owl-migrate/internal/dialect"
	"github.com/cangyunye/go-owl-migrate/internal/transfer/exporter"
)

// tableCtx carries everything one table comparison needs.
type tableCtx struct {
	plan     *TablePlan
	left     *tableRef
	right    *tableRef
	norms    []colNorm // one per select-list position
	keyNorms []colNorm // one per key position
	compared []string  // compared column names (left spelling)
}

// selectColumns lays out the select list shared by both sides: the compared
// columns followed by key columns that are not compared themselves (an
// ignored key column must still travel with every row). Each entry carries
// both spellings and the logical base the values are normalized to.
func selectColumns(tp *TablePlan, lm, rm dialect.TypeMapper) []StoredColumn {
	var cols []StoredColumn
	seen := make(map[string]bool)
	for _, p := range tp.Columns {
		if seen[strings.ToLower(p.Name)] {
			continue
		}
		seen[strings.ToLower(p.Name)] = true
		cols = append(cols, StoredColumn{
			Left: p.Left.ColumnName, Right: p.Right.ColumnName,
			Base: int(p.Type.Base), Cross: p.Cross,
		})
	}
	for i, k := range tp.KeyColumns {
		lc, rc := tp.Left.GetColumn(k), tp.Right.GetColumn(tp.KeyColumnsRight[i])
		lt := lm.ToLogicalType(lc.DataType, lc.DataLength, lc.DataPrecision, lc.DataScale)
		rt := rm.ToLogicalType(rc.DataType, rc.DataLength, rc.DataPrecision, rc.DataScale)
		if !seen[strings.ToLower(k)] {
			seen[strings.ToLower(k)] = true
			cols = append(cols, StoredColumn{
				Left: lc.ColumnName, Right: rc.ColumnName, Base: int(lt.Base),
				Cross: keyClass(lt.Base) != keyClass(rt.Base),
			})
		}
		// Mark the key position on the entry that holds this column.
		for j := range cols {
			if strings.EqualFold(cols[j].Left, lc.ColumnName) {
				cols[j].Key = i + 1
			}
		}
	}
	// Columns present on both sides but excluded from the comparison come
	// last: the comparison never reads them, a sync carries their values.
	for _, lc := range tp.Left.GetColumns() {
		if seen[strings.ToLower(lc.ColumnName)] {
			continue
		}
		rc := tp.Right.GetColumn(lc.ColumnName)
		if rc == nil || !columnComparable(lc) || !columnComparable(rc) {
			continue
		}
		seen[strings.ToLower(lc.ColumnName)] = true
		lt := lm.ToLogicalType(lc.DataType, lc.DataLength, lc.DataPrecision, lc.DataScale)
		rt := rm.ToLogicalType(rc.DataType, rc.DataLength, rc.DataPrecision, rc.DataScale)
		cols = append(cols, StoredColumn{Left: lc.ColumnName, Right: rc.ColumnName, Base: int(lt.Base),
			Cross: keyClass(lt.Base) != keyClass(rt.Base), Carried: true})
	}
	return cols
}

// buildTableCtx renders both table references from the plan.
func (e *Engine) buildTableCtx(l, r *Endpoint, tp *TablePlan) (*tableCtx, error) {
	cols := selectColumns(tp, l.Mapper, r.Mapper)
	var leftNames, rightNames []string
	var norms []colNorm
	for _, c := range cols {
		if c.Carried {
			continue // not part of the comparison's select list
		}
		leftNames = append(leftNames, c.Left)
		rightNames = append(rightNames, c.Right)
		norms = append(norms, newColNorm(dialect.LogicalType{Base: dialect.LogicalBase(c.Base)}, c.Cross, e.cfg.Normalize))
	}
	keyIdx := make([]int, 0, len(tp.KeyColumns))
	for k := 1; k <= len(tp.KeyColumns); k++ { // in key order, not select-list order
		for i, c := range cols {
			if c.Key == k {
				keyIdx = append(keyIdx, i)
			}
		}
	}
	if len(keyIdx) != len(tp.KeyColumns) {
		return nil, fmt.Errorf("compare key %v is not fully covered by the select list", tp.KeyColumns)
	}
	keyNorms := make([]colNorm, len(keyIdx))
	for j, p := range keyIdx {
		keyNorms[j] = norms[p]
	}
	compared := make([]string, 0, len(tp.Columns))
	for _, p := range tp.Columns {
		compared = append(compared, p.Name)
	}

	filter, err := e.tableFilter(tp.Left.TableSchema, tp.Left.TableName)
	if err != nil {
		return nil, err
	}
	leftRef, err := l.newTableRef(tp.Left.TableSchema, tp.Left.TableName, leftNames, tp.KeyColumns, filter)
	if err != nil {
		return nil, err
	}
	rightRef, err := r.newTableRef(tp.Right.TableSchema, tp.Right.TableName, rightNames, tp.KeyColumnsRight, filter)
	if err != nil {
		return nil, err
	}
	leftRef.keyBase, rightRef.keyBase = keyBasesOf(keyNorms), keyBasesOf(keyNorms)
	return &tableCtx{plan: tp, left: leftRef, right: rightRef, norms: norms, keyNorms: keyNorms, compared: compared}, nil
}

// tableFilter resolves the optional WHERE fragment of a table (applied to
// both sides) through the same pattern rules as export.filters.
func (e *Engine) tableFilter(schema, table string) (string, error) {
	if len(e.cfg.Filters) == 0 {
		return "", nil
	}
	frag, ok, err := exporter.ResolvePatternKey(e.cfg.Filters, schema, table)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	if err := exporter.ValidateFilterFragment(frag); err != nil {
		return "", fmt.Errorf("filter for %s.%s: %w", schema, table, err)
	}
	return frag, nil
}

// queryCtx bounds one chunk query (and the streaming of its rows) with the
// configured per-query timeout.
func (e *Engine) queryCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if e.cfg.QueryTimeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, e.cfg.QueryTimeout)
}

// tableRun is the per-table scan state.
type tableRun struct {
	e         *Engine
	tc        *tableCtx
	cur       []any // exclusive lower key bound (bindable); nil = from the start
	pending   []RowDiff
	stats     TableStats
	stored    int64
	truncated bool
	batches   int64
	used      []bool // pairing state of the current left batch
	lastProg  time.Time
}

type lrow struct {
	vals []any
	code string
}

// compareTable scans one table pair and persists its outcome.
func (e *Engine) compareTable(ctx context.Context, l, r *Endpoint, tp *TablePlan) (TableSummary, error) {
	start := time.Now()
	s := TableSummary{
		TableKey: tp.TableKey, SchemaIssues: tp.Issues,
		KeyColumns: tp.KeyColumns, KeyColumnsRight: tp.KeyColumnsRight, KeySource: tp.KeySource,
		LeftTable:  tp.Left.TableSchema + "." + tp.Left.TableName,
		RightTable: tp.Right.TableSchema + "." + tp.Right.TableName,
	}
	storeCtx := context.WithoutCancel(ctx)
	tc, err := e.buildTableCtx(l, r, tp)
	if err != nil {
		s.Status, s.Error = StatusFailed, err.Error()
		_ = e.store.UpdateTable(storeCtx, &s)
		return s, fmt.Errorf("%s: %w", tp.TableKey, err)
	}
	s.ComparedColumns = tc.compared

	ql, closeL, err := beginSnapshot(ctx, l, e.cfg.Snapshot)
	if err != nil {
		s.Status, s.Error = StatusFailed, err.Error()
		_ = e.store.UpdateTable(storeCtx, &s)
		return s, fmt.Errorf("%s: begin snapshot: %w", tp.TableKey, err)
	}
	defer closeL()
	qr, closeR, err := beginSnapshot(ctx, r, e.cfg.Snapshot)
	if err != nil {
		s.Status, s.Error = StatusFailed, err.Error()
		_ = e.store.UpdateTable(storeCtx, &s)
		return s, fmt.Errorf("%s: begin snapshot: %w", tp.TableKey, err)
	}
	defer closeR()
	if strings.EqualFold(strings.TrimSpace(e.cfg.Snapshot), "consistent") {
		for _, ep := range []*Endpoint{l, r} {
			if ep.Family == "oracle" {
				s.Warnings = append(s.Warnings, ep.Side.String()+": Oracle is statement-level consistent only; quiesce writes for a stable result")
			}
		}
	}

	run := &tableRun{e: e, tc: tc}
	// Resume after the last fully processed key range of an interrupted run.
	if prev, err := e.store.GetTable(storeCtx, tp.TableKey); err == nil && prev.Status == StatusInterrupted && prev.Cursor != "" {
		if cur, err := decodeCursor(prev.Cursor); err == nil && len(cur) == len(tp.KeyColumns) {
			run.cur = cur
			s.LeftRows, s.RightRows, s.Matched = prev.LeftRows, prev.RightRows, prev.Matched
			s.OnlyLeft, s.OnlyRight, s.Modified = prev.OnlyLeft, prev.OnlyRight, prev.Modified
			run.stored, s.DiffStored = prev.DiffStored, prev.DiffStored
			s.Truncated = prev.Truncated
			s.Warnings = append(s.Warnings, "resumed from the checkpoint of the interrupted run")
		}
	}

	err = run.scan(ctx, ql, qr, l, r, &s)
	// The store carries the authoritative counters (each chunk commits its
	// deltas); fold them back before deciding the status.
	if rec, gerr := e.store.GetTable(storeCtx, tp.TableKey); gerr == nil {
		s.LeftRows, s.RightRows = rec.LeftRows, rec.RightRows
		s.Matched, s.OnlyLeft, s.OnlyRight, s.Modified = rec.Matched, rec.OnlyLeft, rec.OnlyRight, rec.Modified
		s.DiffStored, s.Truncated = rec.DiffStored, rec.Truncated
	} else if err == nil {
		err = gerr
	}
	if err == nil && e.cfg.Reverify {
		if err = e.reverify(ctx, l, r, tc, &s); err != nil {
			err = fmt.Errorf("re-verify: %w", err)
		}
	}
	s.DurationMs = time.Since(start).Milliseconds()
	if err != nil {
		// After the first committed chunk the table resumes from its cursor.
		// Keep the counters of the chunks that were committed.
		if run.batches > 0 || ctx.Err() != nil {
			s.Status = StatusInterrupted
		} else {
			s.Status = StatusFailed
		}
		s.Error = err.Error()
		_ = e.store.UpdateTable(storeCtx, &s)
		return s, fmt.Errorf("%s: %w", tp.TableKey, err)
	}
	s.Status = finalStatus(&s)
	if s.Truncated {
		s.Warnings = append(s.Warnings, fmt.Sprintf("difference storage capped at %d rows: the remaining differences are counted but not listed; sync this table as a whole", e.cfg.MaxDiffRowsPerTable))
	}
	if err := e.store.UpdateTable(storeCtx, &s); err != nil {
		return s, fmt.Errorf("%s: persist result: %w", tp.TableKey, err)
	}
	if e.cfg.Progress != nil {
		e.cfg.Progress(ProgressEvent{TableKey: s.TableKey, LeftRows: s.LeftRows, RightRows: s.RightRows,
			Diffs: s.DiffTotal(), Batches: run.batches, Stage: "done"})
	}
	return s, nil
}

// finalStatus derives the table status from its counters and schema issues.
func finalStatus(s *TableSummary) TableStatus {
	if s.DiffTotal() > 0 {
		return StatusDifferent
	}
	for _, is := range s.SchemaIssues {
		if structuralIssue(is) {
			return StatusSchemaDiff
		}
	}
	return StatusEqual
}

// scan walks the key space in closed ranges. Each left batch defines the
// range (prev, last]; the right side is read over the same range and paired
// by key, so an inserted or missing row on either side can never shift the
// windows against each other.
func (run *tableRun) scan(ctx context.Context, ql, qr querier, l, r *Endpoint, s *TableSummary) error {
	limit := run.e.cfg.BatchSize
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch, budgetHit, err := run.readLeft(ctx, ql, l, limit)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		next := run.keyBinds(batch[len(batch)-1].vals, run.tc.left)
		if err := run.matchRange(ctx, qr, r, batch, next); err != nil {
			return err
		}
		for i := range batch {
			if !run.used[i] {
				run.emit(OnlyLeft, batch[i].vals, nil, nil, nil, nil)
			}
		}
		cursor, err := encodeCursor(next)
		if err != nil {
			return err
		}
		if err := run.flush(ctx, cursor); err != nil {
			return err
		}
		run.cur = next
		run.batches++
		run.progress(s, false)
		if budgetHit {
			// The batch outran the memory budget: halve the page so wide
			// rows (LOBs) cannot pile up. The loop continues because the
			// page was cut short by us, not exhausted by the database.
			limit = max(1, limit/2)
			continue
		}
		if len(batch) < limit {
			break // left side exhausted
		}
	}
	// Everything on the right beyond the last left key (including the whole
	// table when the left is empty) only exists there. The cursor advances
	// through the right keys so an interrupted tail sweep resumes cleanly.
	return run.tail(ctx, qr, r, s)
}

// readLeft fetches the next driving batch. It stops early once the batch
// exceeds the memory budget (budgetHit) — at least one row is always read.
func (run *tableRun) readLeft(ctx context.Context, q querier, ep *Endpoint, limit int) ([]lrow, bool, error) {
	tc := run.tc
	query, args := ep.rangeQuery(tc.left, run.cur, nil, limit)
	ctx, cancel := run.e.queryCtx(ctx)
	defer cancel()
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, fmt.Errorf("keyset read failed [SQL: %s]: %w", query, err)
	}
	defer rows.Close()
	var batch []lrow
	var size int64
	for rows.Next() {
		vals, err := scanRow(rows, len(tc.left.Columns))
		if err != nil {
			return nil, false, err
		}
		batch = append(batch, lrow{vals: vals, code: keyCode(vals, tc.left.keyIdx, tc.keyNorms)})
		size += int64(approxSize(vals))
		if size > run.e.cfg.MaxBatchBytes {
			return batch, true, rows.Err()
		}
	}
	return batch, false, rows.Err()
}

// matchRange streams the right rows of (cur, upper] and pairs them with the
// left batch by key. Right rows are processed one at a time, so a range that
// holds far more right rows than left ones costs no extra memory.
func (run *tableRun) matchRange(ctx context.Context, q querier, r *Endpoint, batch []lrow, upper []any) error {
	tc := run.tc
	index := make(map[string][]int, len(batch))
	for i := range batch {
		index[batch[i].code] = append(index[batch[i].code], i)
	}
	run.used = make([]bool, len(batch))
	query, args := r.rangeQuery(tc.right, run.cur, upper, 0)
	ctx, cancel := run.e.queryCtx(ctx)
	defer cancel()
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("range read failed [SQL: %s]: %w", query, err)
	}
	defer rows.Close()
	run.stats.LeftRows += int64(len(batch))
	for rows.Next() {
		vals, err := scanRow(rows, len(tc.right.Columns))
		if err != nil {
			return err
		}
		run.stats.RightRows++
		run.pair(index, keyCode(vals, tc.right.keyIdx, tc.keyNorms), batch, vals)
	}
	return rows.Err()
}

// pair matches one right row with a left row of the same key.
func (run *tableRun) pair(index map[string][]int, code string, batch []lrow, rvals []any) {
	tc := run.tc
	grp := index[code]
	if len(grp) == 0 {
		run.emit(OnlyRight, nil, rvals, nil, nil, nil)
		return
	}
	if len(grp) == 1 && !run.used[grp[0]] {
		i := grp[0]
		run.used[i] = true
		diff, lc, rc := diffColumns(batch[i].vals, rvals, tc.norms)
		if len(diff) == 0 {
			run.stats.Matched++
			return
		}
		run.emit(Modified, batch[i].vals, rvals, diff, lc, rc)
		return
	}
	// Duplicate keys (a user-chosen non-unique key): prefer an identical
	// row, otherwise pair with the first free one.
	fallback := -1
	for _, i := range grp {
		if run.used[i] {
			continue
		}
		if fallback < 0 {
			fallback = i
		}
		if diff, _, _ := diffColumns(batch[i].vals, rvals, tc.norms); len(diff) == 0 {
			run.used[i] = true
			run.stats.Matched++
			return
		}
	}
	if fallback < 0 {
		run.emit(OnlyRight, nil, rvals, nil, nil, nil)
		return
	}
	run.used[fallback] = true
	diff, lc, rc := diffColumns(batch[fallback].vals, rvals, tc.norms)
	run.emit(Modified, batch[fallback].vals, rvals, diff, lc, rc)
}

// emit counts a difference and stores it unless the per-table cap is hit.
func (run *tableRun) emit(typ DiffType, lvals, rvals []any, diff []int, lcodes, rcodes []string) {
	switch typ {
	case OnlyLeft:
		run.stats.OnlyLeft++
	case OnlyRight:
		run.stats.OnlyRight++
	default:
		run.stats.Modified++
	}
	if max := run.e.cfg.MaxDiffRowsPerTable; max > 0 && run.stored >= int64(max) {
		run.truncated = true
		return
	}
	run.pending = append(run.pending, run.build(typ, lvals, rvals, diff, lcodes, rcodes))
	run.stored++
}

// build renders one stored difference. ONLY_* rows keep the whole row as
// preview; MODIFIED rows keep the key plus the differing columns only.
func (run *tableRun) build(typ DiffType, lvals, rvals []any, diff []int, lcodes, rcodes []string) RowDiff {
	tc := run.tc
	rd := RowDiff{TableKey: tc.plan.TableKey, DiffType: typ, SyncStatus: SyncPending}
	if typ == OnlyRight {
		kc := keyCells(rvals, tc.right.keyIdx, tc.keyNorms)
		rd.KeyJSON, rd.KeyBind = keyRecord(kc, tc.plan.KeyColumns)
		rd.Right = run.preview(rvals, allPositions(len(tc.right.Columns)), tc.right.Columns)
		rd.RightHash = fingerprint(codesOf(rvals, tc.norms))
		return rd
	}
	kc := keyCells(lvals, tc.left.keyIdx, tc.keyNorms)
	rd.KeyJSON, rd.KeyBind = keyRecord(kc, tc.plan.KeyColumns)
	if typ == OnlyLeft {
		rd.Left = run.preview(lvals, allPositions(len(tc.left.Columns)), tc.left.Columns)
		rd.LeftHash = fingerprint(codesOf(lvals, tc.norms))
		return rd
	}
	rd.DiffCols = make([]string, len(diff))
	pos := make([]int, 0, len(diff)+len(tc.left.keyIdx))
	for i, p := range diff {
		rd.DiffCols[i] = tc.left.Columns[p]
		pos = append(pos, p)
	}
	pos = append(pos, tc.left.keyIdx...)
	rd.Left = run.preview(lvals, pos, tc.left.Columns)
	rd.Right = run.preview(rvals, pos, tc.right.Columns)
	rd.LeftHash, rd.RightHash = fingerprint(lcodes), fingerprint(rcodes)
	return rd
}

func (run *tableRun) preview(vals []any, pos []int, names []string) map[string]any {
	m := make(map[string]any, len(pos))
	for _, p := range pos {
		m[names[p]] = run.tc.norms[p].normalize(vals[p]).display(run.e.cfg.PreviewBytes)
	}
	return m
}

func allPositions(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// flush commits the pending differences, the counter deltas and the resume
// cursor in one transaction.
func (run *tableRun) flush(ctx context.Context, cursor string) error {
	if len(run.pending) == 0 && run.stats == (TableStats{}) {
		return nil
	}
	st := run.stats
	st.Truncated = run.truncated
	if err := run.e.store.CommitChunk(ctx, run.tc.plan.TableKey, run.pending, st, cursor); err != nil {
		return fmt.Errorf("persist chunk: %w", err)
	}
	run.pending, run.stats = nil, TableStats{}
	if testAfterFlush != nil {
		testAfterFlush(run)
	}
	return nil
}

// testAfterFlush is a test-only hook invoked after every committed chunk
// (resume tests interrupt the scan at a deterministic point).
var testAfterFlush func(run *tableRun)

// tail emits every right row beyond the last left key as ONLY_RIGHT.
func (run *tableRun) tail(ctx context.Context, q querier, r *Endpoint, s *TableSummary) error {
	tc := run.tc
	query, args := r.rangeQuery(tc.right, run.cur, nil, 0)
	// The tail is one unbounded stream: it gets the whole scan context, not
	// the per-query timeout, or a long tail would always be cut off.
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("tail read failed [SQL: %s]: %w", query, err)
	}
	defer rows.Close()
	for rows.Next() {
		vals, err := scanRow(rows, len(tc.right.Columns))
		if err != nil {
			return err
		}
		run.stats.RightRows++
		run.emit(OnlyRight, nil, vals, nil, nil, nil)
		run.cur = run.keyBinds(vals, tc.right)
		if len(run.pending) >= run.e.cfg.BatchSize {
			cursor, err := encodeCursor(run.cur)
			if err != nil {
				return err
			}
			if err := run.flush(ctx, cursor); err != nil {
				return err
			}
			run.progress(s, false)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	cursor, err := encodeCursor(run.cur)
	if err != nil {
		return err
	}
	return run.flush(ctx, cursor)
}

func (run *tableRun) keyBinds(vals []any, ref *tableRef) []any {
	return keyBinds(keyCells(vals, ref.keyIdx, run.tc.keyNorms))
}

func (run *tableRun) progress(s *TableSummary, force bool) {
	p := run.e.cfg.Progress
	if p == nil {
		return
	}
	now := time.Now()
	if !force && now.Sub(run.lastProg) < 2*time.Second {
		return
	}
	run.lastProg = now
	p(ProgressEvent{
		TableKey:  s.TableKey,
		LeftRows:  s.LeftRows + run.stats.LeftRows,
		RightRows: s.RightRows + run.stats.RightRows,
		Diffs:     s.DiffTotal() + run.stats.OnlyLeft + run.stats.OnlyRight + run.stats.Modified,
		Batches:   run.batches,
		Chunk:     describeKey(run.cur),
		Stage:     "scanning",
	})
}

// describeKey renders a cursor key for progress output.
func describeKey(binds []any) string {
	parts := make([]string, len(binds))
	for i, v := range binds {
		parts[i] = truncateText(fmt.Sprint(v), 40)
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

// ── key helpers ──

func keyCode(vals []any, keyIdx []int, keyNorms []colNorm) string {
	if len(keyIdx) == 1 {
		return keyNorms[0].normalize(vals[keyIdx[0]]).Code
	}
	var sb strings.Builder
	for j, p := range keyIdx {
		sb.WriteString(keyNorms[j].normalize(vals[p]).Code)
		sb.WriteByte(0x1f)
	}
	return sb.String()
}

// bindCode is keyCode for re-bound key values (the typed cursor encoding).
func bindCode(binds []any, keyNorms []colNorm) string {
	if len(binds) == 1 {
		return keyNorms[0].normalize(binds[0]).Code
	}
	var sb strings.Builder
	for j, v := range binds {
		sb.WriteString(keyNorms[j].normalize(v).Code)
		sb.WriteByte(0x1f)
	}
	return sb.String()
}

func keyCells(vals []any, keyIdx []int, keyNorms []colNorm) []cell {
	out := make([]cell, len(keyIdx))
	for j, p := range keyIdx {
		out[j] = keyNorms[j].normalize(vals[p])
	}
	return out
}

func keyBinds(cells []cell) []any {
	out := make([]any, len(cells))
	for i, c := range cells {
		out[i] = c.Bind
	}
	return out
}

// keyRecord renders a key as its JSON preview and its typed bind encoding.
func keyRecord(cells []cell, names []string) (string, string) {
	m := make(map[string]any, len(cells))
	for i, c := range cells {
		m[names[i]] = c.display(1 << 20)
	}
	b, _ := json.Marshal(m)
	enc, _ := encodeCursor(keyBinds(cells))
	return string(b), enc
}

// ── re-verify ──

// lookup fetches rows by key on one side: code → raw values.
func lookup(ctx context.Context, ep *Endpoint, ref *tableRef, keys [][]any, keyNorms []colNorm) (map[string][]any, error) {
	rows, _, err := lookupOn(ctx, ep.DB, ep, ref, keys, keyNorms, false)
	return rows, err
}

// lookupOn fetches rows by key through q — the pool, or the write
// transaction for a locking read — and returns them keyed by code together
// with the driver type names of the select list.
func lookupOn(ctx context.Context, q querier, ep *Endpoint, ref *tableRef, keys [][]any, keyNorms []colNorm, lock bool) (map[string][]any, []string, error) {
	out := make(map[string][]any, len(keys))
	var typeNames []string
	for start := 0; start < len(keys); start += 100 {
		end := min(start+100, len(keys))
		var batch [][]any
		for _, k := range keys[start:end] {
			if len(k) == len(ref.keyIdx) {
				batch = append(batch, k)
			}
		}
		if len(batch) == 0 {
			continue
		}
		query, args := ep.lookupQuery(ref, batch, lock)
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, nil, fmt.Errorf("key lookup failed [SQL: %s]: %w", query, err)
		}
		if typeNames == nil {
			if cts, err := rows.ColumnTypes(); err == nil {
				for _, ct := range cts {
					typeNames = append(typeNames, ct.DatabaseTypeName())
				}
			}
		}
		for rows.Next() {
			vals, err := scanRow(rows, len(ref.Columns))
			if err != nil {
				rows.Close()
				return nil, nil, err
			}
			code := keyCode(vals, ref.keyIdx, keyNorms)
			if _, dup := out[code]; !dup {
				out[code] = vals
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, err
		}
		rows.Close()
	}
	return out, typeNames, nil
}

// reverify re-reads every stored difference by key on both sides and drops
// the ones that vanished since the scan (transient drift on a live
// database), so the report only lists differences that still exist.
func (e *Engine) reverify(ctx context.Context, l, r *Endpoint, tc *tableCtx, s *TableSummary) error {
	if s.DiffStored == 0 {
		return nil
	}
	run := &tableRun{e: e, tc: tc}
	var (
		buf     []RowDiff
		removed []int64
	)
	decType := func(t DiffType) {
		switch t {
		case OnlyLeft:
			s.OnlyLeft--
		case OnlyRight:
			s.OnlyRight--
		default:
			s.Modified--
		}
	}
	apply := func() error {
		if len(buf) == 0 {
			return nil
		}
		keys := make([][]any, len(buf))
		codes := make([]string, len(buf))
		for i := range buf {
			b, err := decodeCursor(buf[i].KeyBind)
			if err != nil || len(b) != len(tc.plan.KeyColumns) {
				continue
			}
			keys[i] = b
			codes[i] = bindCode(b, tc.keyNorms)
		}
		lrows, err := lookup(ctx, l, tc.left, keys, tc.keyNorms)
		if err != nil {
			return err
		}
		rrows, err := lookup(ctx, r, tc.right, keys, tc.keyNorms)
		if err != nil {
			return err
		}
		for i := range buf {
			rd := &buf[i]
			if keys[i] == nil {
				continue
			}
			lv, lok := lrows[codes[i]]
			rv, rok := rrows[codes[i]]
			switch {
			case lok && rok:
				diff, lc, rc := diffColumns(lv, rv, tc.norms)
				if rd.DiffType != Modified {
					decType(rd.DiffType)
					s.Modified++
					if rd.DiffType == OnlyLeft {
						s.RightRows++
					} else {
						s.LeftRows++
					}
				}
				if len(diff) == 0 {
					removed = append(removed, rd.ID)
					s.Modified--
					s.Matched++
					continue
				}
				fresh := run.build(Modified, lv, rv, diff, lc, rc)
				fresh.ID, fresh.SyncStatus = rd.ID, rd.SyncStatus
				if err := e.store.UpdateRow(ctx, &fresh); err != nil {
					return err
				}
			case lok:
				if rd.DiffType != OnlyLeft {
					decType(rd.DiffType)
					s.OnlyLeft++
					if rd.DiffType == Modified {
						s.RightRows--
					}
					fresh := run.build(OnlyLeft, lv, nil, nil, nil, nil)
					fresh.ID, fresh.SyncStatus = rd.ID, rd.SyncStatus
					if err := e.store.UpdateRow(ctx, &fresh); err != nil {
						return err
					}
				}
			case rok:
				if rd.DiffType != OnlyRight {
					decType(rd.DiffType)
					s.OnlyRight++
					if rd.DiffType == Modified {
						s.LeftRows--
					}
					fresh := run.build(OnlyRight, nil, rv, nil, nil, nil)
					fresh.ID, fresh.SyncStatus = rd.ID, rd.SyncStatus
					if err := e.store.UpdateRow(ctx, &fresh); err != nil {
						return err
					}
				}
			default:
				removed = append(removed, rd.ID)
				decType(rd.DiffType)
				if rd.DiffType != OnlyRight {
					s.LeftRows--
				}
				if rd.DiffType != OnlyLeft {
					s.RightRows--
				}
			}
		}
		buf = buf[:0]
		return nil
	}
	if err := e.store.EachRow(ctx, tc.plan.TableKey, nil, func(rd RowDiff) error {
		buf = append(buf, rd)
		if len(buf) >= 100 {
			return apply()
		}
		return nil
	}); err != nil {
		return err
	}
	if err := apply(); err != nil {
		return err
	}
	if err := e.store.DeleteRows(ctx, removed); err != nil {
		return err
	}
	s.DiffStored -= int64(len(removed))
	if e.cfg.Progress != nil {
		e.cfg.Progress(ProgressEvent{TableKey: s.TableKey, LeftRows: s.LeftRows, RightRows: s.RightRows,
			Diffs: s.DiffTotal(), Batches: 0, Stage: "reverify"})
	}
	return nil
}
