package diff

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/cangyunye/go-owl-migrate/internal/dialect"
)

// RunSync applies the selected differences, or writes them out as SQL
// scripts. A dry run only resolves the plan and touches no database.
//
// Every statement is guarded by a re-read of the rows it touches: the value
// comes fresh from the source database, and a row on the destination that
// changed or vanished since the compare is reported as CONFLICT instead of
// being overwritten.
func RunSync(ctx context.Context, req *SyncRequest) (*SyncResult, error) {
	plan, tables, err := PlanSync(ctx, req)
	if err != nil {
		return nil, err
	}
	res := &SyncResult{DryRun: req.DryRun, SQLOnly: strings.TrimSpace(req.SQLOut) != "", Plan: *plan}
	if req.DryRun || len(tables) == 0 {
		return res, nil
	}
	if req.Left == nil || req.Right == nil {
		return nil, fmt.Errorf("sync needs both endpoints")
	}
	x := newSyncer(req)
	meta, err := req.Store.Meta(ctx)
	if err != nil {
		return nil, err
	}
	// The comparison rules of the run: fingerprints are only comparable to
	// the stored pre-images when they are recomputed with the same rules.
	if raw := meta["normalize"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &x.opts); err != nil {
			return nil, fmt.Errorf("the diff record's normalization options are unreadable: %w", err)
		}
	}

	bound := make(map[string]*syncTable, len(tables))
	byKey := make(map[string]*syncTablePlan, len(tables))
	for i := range tables {
		tp := &tables[i]
		st, err := newSyncTable(tp.rec, req.Left, req.Right, x.opts)
		if err != nil {
			return nil, err
		}
		bound[tp.TableKey], byKey[tp.TableKey] = st, tp
	}
	for i := range tables {
		for _, a := range tables[i].acts {
			if a.refused {
				_ = req.Store.SetSync(ctx, a.rd.ID, SyncSkipped, string(a.dir), "delete not allowed: allow_delete is off", "DELETE "+a.rd.KeyJSON)
			}
		}
	}
	// The undo files are created before the first write: a destination
	// whose undo cannot be recorded is not written to.
	if !x.cfg.NoBackup {
		sides := map[Direction]bool{}
		for i := range tables {
			for _, a := range tables[i].acts {
				switch a.dir {
				case L2R, R2L:
					if !a.refused {
						sides[a.dir] = true
					}
				case dirNewer: // either side may win
					sides[L2R], sides[R2L] = true, true
				}
			}
		}
		for _, dir := range []Direction{L2R, R2L} {
			if sides[dir] {
				ep := req.Right
				if dir == R2L {
					ep = req.Left
				}
				x.fileFor("rollback", dir, ep.Family)
			}
		}
		if x.fileErr != nil {
			return x.finish(ctx, res, x.fileErr)
		}
	}

	// Deletes go child → parent and inserts parent → child on the
	// destination, following its foreign keys. The catalog names the
	// destination's tables; the plan's keys are the left table names, so the
	// edges are translated through the records before they are used.
	edges := map[Side][][2]string{}
	fkFor := func(side Side) [][2]string {
		if e, ok := edges[side]; ok {
			return e
		}
		ep, keys := req.Right, map[string]string{}
		if side == Left {
			ep = req.Left
		}
		for i := range tables {
			name := tables[i].rec.RightTable
			if side == Left {
				name = tables[i].rec.LeftTable
			}
			keys[strings.ToLower(name)] = tables[i].TableKey
		}
		var translated [][2]string
		for _, e := range fkEdges(ctx, ep) {
			child, okChild := keys[e[0]]
			parent, okParent := keys[e[1]]
			if okChild && okParent {
				// fkOrder matches lower-cased names.
				translated = append(translated, [2]string{strings.ToLower(child), strings.ToLower(parent)})
			}
		}
		edges[side] = translated
		return translated
	}
	for _, ph := range []struct {
		op      string
		reverse bool
	}{{OpDelete, true}, {OpUpdate, false}, {OpInsert, false}} {
		for _, dir := range []Direction{L2R, R2L} {
			var keys []string
			for i := range tables {
				if acts := actionsOf(&tables[i], ph.op, dir); len(acts) > 0 {
					keys = append(keys, tables[i].TableKey)
				}
			}
			for _, key := range fkOrder(fkFor(dir.Destination()), keys, ph.reverse) {
				err := x.applyGroup(ctx, bound[key], actionsOf(byKey[key], ph.op, dir), ph.op, dir)
				if x.bailed(err) {
					return x.finish(ctx, res, err)
				}
			}
		}
		if ph.op == OpUpdate {
			for i := range tables {
				if acts := actionsOf(&tables[i], OpUpdate, dirNewer); len(acts) > 0 {
					err := x.applyNewer(ctx, bound[tables[i].TableKey], acts)
					if x.bailed(err) {
						return x.finish(ctx, res, err)
					}
				}
			}
		}
		if x.stopped {
			break
		}
	}
	return x.finish(ctx, res, x.stopErr)
}

func actionsOf(tp *syncTablePlan, op string, dir Direction) []syncAction {
	var out []syncAction
	for _, a := range tp.acts {
		if !a.refused && a.op == op && a.dir == dir {
			out = append(out, a)
		}
	}
	return out
}

// syncer executes one sync request.
type syncer struct {
	req         *SyncRequest
	cfg         SyncConfig
	opts        NormalizeOptions
	store       *Store
	rollbackDir string
	// stamp names the run's files: every run writes its own.
	stamp   string
	results map[string]*SyncTableResult
	// files are the run's output files, by "sync:<direction>" and
	// "rollback:<side>".
	files map[string]*scriptFile
	// sections remembers the table blocks already written to a script, and
	// synced the tables each side received (for the scripts' guards).
	sections map[string]bool
	synced   map[Side][]guardedTable
	// fileErr is the failure that kept a file from being created; every
	// later write reports it instead of losing statements silently.
	fileErr error
	stopped bool
	stopErr error
}

func newSyncer(req *SyncRequest) *syncer {
	cfg := req.Config
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 500
	}
	if cfg.OnError == "" {
		cfg.OnError = "stop"
	}
	if cfg.Logger == nil {
		cfg.Logger = zap.NewNop()
	}
	dir := strings.TrimSpace(req.BackupDir)
	if dir == "" {
		dir = filepath.Dir(req.Store.Path())
	}
	return &syncer{req: req, cfg: cfg, store: req.Store, rollbackDir: dir,
		stamp:    time.Now().Format("20060102T150405"),
		results:  map[string]*SyncTableResult{},
		files:    map[string]*scriptFile{},
		sections: map[string]bool{},
		synced:   map[Side][]guardedTable{},
	}
}

// bailed reports whether the run must stop (an error, or a cancelled context).
func (x *syncer) bailed(err error) bool {
	if err == nil {
		return false
	}
	x.stopped = true
	x.stopErr = err
	return true
}

func (x *syncer) finish(ctx context.Context, res *SyncResult, err error) (*SyncResult, error) {
	keys := make([]string, 0, len(x.results))
	for k := range x.results {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r := x.results[k]
		res.Tables = append(res.Tables, *r)
		res.Applied.Inserts += r.Applied.Inserts
		res.Applied.Updates += r.Applied.Updates
		res.Applied.Deletes += r.Applied.Deletes
		res.Noops += r.Noops
		res.Conflicts += r.Conflicts
		res.Failed += r.Failed
	}
	// The files on disk always hold what was applied; closing them turns
	// the rollback files into scripts that run top to bottom.
	if werr := x.finalize(ctx, err == nil); werr != nil {
		res.Warnings = append(res.Warnings, werr.Error())
		x.cfg.Logger.Warn("close sync scripts", zap.Error(werr))
	}
	for key, f := range x.files {
		if _, statErr := os.Stat(f.path); statErr != nil {
			continue // removed: nothing was applied to this side
		}
		if strings.HasPrefix(key, "rollback:") {
			res.RollbackFiles = append(res.RollbackFiles, f.path)
		} else {
			res.SQLFiles = append(res.SQLFiles, f.path)
		}
	}
	sort.Strings(res.SQLFiles)
	sort.Strings(res.RollbackFiles)
	if err != nil {
		res.Error = err.Error()
	}
	return res, err
}

func (x *syncer) result(tableKey string, dir Direction) *SyncTableResult {
	r, ok := x.results[tableKey]
	if !ok {
		r = &SyncTableResult{TableKey: tableKey, Direction: dir}
		x.results[tableKey] = r
	}
	return r
}

// group is one (table, operation, direction) unit of work.
type group struct {
	tbl             *syncTable
	op              string
	dir             Direction
	dst, src        *Endpoint
	dstRef, srcRef  *tableRef
	norms, keyNorms []colNorm
	stmtSQL         string
	setPos          []int // select-list positions written by an UPDATE
	// schema and table name the destination table.
	schema, table string
	// cmp is the number of leading select-list positions the compare covered;
	// the positions after them are carried columns (present on both sides,
	// excluded from the compare): an INSERT and a delete rollback write them,
	// an UPDATE never does.
	cmp  int
	sess execer
}

// fingerprintOf recomputes a destination row's compare-time fingerprint from
// the compared positions of a row read with the full select list.
func (g *group) fingerprintOf(vals []any) string {
	return fingerprint(codesOf(vals[:g.cmp], g.norms[:g.cmp]))
}

// differs reports whether two full rows differ on the compared positions.
func (g *group) differs(a, b []any) bool {
	d, _, _ := diffColumns(a[:g.cmp], b[:g.cmp], g.norms[:g.cmp])
	return len(d) > 0
}

func (x *syncer) group(st *syncTable, op string, dir Direction) *group {
	g := &group{tbl: st, op: op, dir: dir, norms: st.tc.norms, keyNorms: st.tc.keyNorms, cmp: st.cmp,
		dst: x.req.Right, src: x.req.Left, dstRef: st.tc.right, srcRef: st.tc.left}
	g.schema, g.table = splitQualified(st.rec.RightTable)
	if dir == R2L {
		g.dst, g.src, g.dstRef, g.srcRef = x.req.Left, x.req.Right, st.tc.left, st.tc.right
		g.schema, g.table = splitQualified(st.rec.LeftTable)
	}
	g.sess = nil
	keySet := make(map[int]bool, len(g.dstRef.keyIdx))
	for _, p := range g.dstRef.keyIdx {
		keySet[p] = true
	}
	for i := 0; i < g.cmp; i++ { // carried columns are never written by an UPDATE
		if !keySet[i] {
			g.setPos = append(g.setPos, i) // keys never change: every other compared column is written
		}
	}
	g.stmtSQL = parameterized(g.dst, g.dstRef, op, g.setPos)
	return g
}

// parameterized renders the statement of one operation with bind tokens.
func parameterized(dst *Endpoint, ref *tableRef, op string, setPos []int) string {
	b := &bindSeq{ep: dst}
	keyWhere := func() string {
		eqs := make([]string, len(ref.keyQuot))
		for i, k := range ref.keyQuot {
			eqs[i] = k + " = " + b.keyTok(ref.base(i))
		}
		return strings.Join(eqs, " AND ")
	}
	switch op {
	case OpInsert:
		toks := make([]string, len(ref.Columns))
		for i := range toks {
			toks[i] = b.tok()
		}
		return fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", ref.from, ref.selectList, strings.Join(toks, ", "))
	case OpUpdate:
		sets := make([]string, len(setPos))
		for i, p := range setPos {
			sets[i] = ref.quoted[p] + " = " + b.tok()
		}
		return fmt.Sprintf("UPDATE %s SET %s WHERE %s", ref.from, strings.Join(sets, ", "), keyWhere())
	default:
		return fmt.Sprintf("DELETE FROM %s WHERE %s", ref.from, keyWhere())
	}
}

// literal renders the statement of an operation with literal values (SQL
// scripts and rollback files): the same statement parameterized renders,
// with every value typed by the column it lands in.
func (g *group) literal(op string, args []any) string {
	ref := g.dstRef
	lits := make([]string, len(args))
	for i, a := range args {
		lits[i] = g.lit(a, g.baseOfArg(op, i))
	}
	next := 0
	take := func() string {
		if next >= len(lits) {
			return "NULL"
		}
		s := lits[next]
		next++
		return s
	}
	switch op {
	case OpInsert:
		toks := make([]string, len(ref.Columns))
		for i := range toks {
			toks[i] = take()
		}
		return fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", ref.from, ref.selectList, strings.Join(toks, ", "))
	case OpUpdate:
		sets := make([]string, len(g.setPos))
		for i, p := range g.setPos {
			sets[i] = ref.quoted[p] + " = " + take()
		}
		return fmt.Sprintf("UPDATE %s SET %s WHERE %s", ref.from, strings.Join(sets, ", "), ref.keyLiterals(take))
	default:
		return fmt.Sprintf("DELETE FROM %s WHERE %s", ref.from, ref.keyLiterals(take))
	}
}

// lit renders one value for a column of a logical base.
func (g *group) lit(v any, base dialect.LogicalBase) string {
	switch x := v.(type) {
	case time.Time:
		return timeLiteral(x, g.dst.Family, base)
	case timeText: // a temporal key bound as text: the literal it converts from
		return x.fn + "('" + x.text + "', '" + x.layout + "')"
	}
	return sqlLiteral(v, g.dst.Family)
}

// baseOfArg returns the logical type of the column the i-th argument of an
// operation is bound to: a select-list position for INSERT and the SET part
// of UPDATE, a key column after them and for DELETE.
func (g *group) baseOfArg(op string, i int) dialect.LogicalBase {
	if op == OpInsert {
		if i < len(g.norms) {
			return g.norms[i].base
		}
		return 0
	}
	if op == OpUpdate {
		if i < len(g.setPos) {
			return g.norms[g.setPos[i]].base
		}
		i -= len(g.setPos)
	}
	if i < len(g.keyNorms) {
		return g.keyNorms[i].base
	}
	return 0
}

// keyLiterals renders "k1 = <take()> AND k2 = <take()>".
func (ref *tableRef) keyLiterals(take func() string) string {
	eqs := make([]string, len(ref.keyQuot))
	for i, k := range ref.keyQuot {
		eqs[i] = k + " = " + take()
	}
	return strings.Join(eqs, " AND ")
}

// args converts one row into bind values in statement order. bin marks the
// binary positions of the row's origin: text-ish []byte must become string
// before it is bound again (PostgreSQL would send it as bytea).
func (g *group) args(vals []any, bin []bool, key []any) []any {
	return g.argsFor(g.op, vals, bin, g.keyArgs(key))
}

// keyArgs converts compare-key values into what the statement binds (on
// Oracle a time key travels as text, see keyBind).
func (g *group) keyArgs(key []any) []any {
	out := make([]any, len(key))
	for i, v := range key {
		base := dialect.LogicalBase(0)
		if i < len(g.keyNorms) {
			base = g.keyNorms[i].base
		}
		out[i] = keyBind(g.dst, v, base)
	}
	return out
}

// argsFor is args for an explicit operation (the undo of a statement has
// the operation it reverses).
func (g *group) argsFor(op string, vals []any, bin []bool, key []any) []any {
	switch op {
	case OpInsert:
		out := make([]any, len(vals))
		for i, v := range vals {
			out[i] = bindOf(v, bin[i])
		}
		return out
	case OpUpdate:
		out := make([]any, 0, len(g.setPos)+len(key))
		for _, p := range g.setPos {
			out = append(out, bindOf(vals[p], bin[p]))
		}
		return append(out, key...)
	default:
		return append([]any(nil), key...)
	}
}

// inverseSQL renders the undo of one applied statement: an INSERT is undone
// by key, an UPDATE restores the before-image, a DELETE re-inserts it.
func inverseSQL(g *group, before []any, bin []bool, key []any) string {
	switch g.op {
	case OpInsert:
		return g.literal(OpDelete, g.argsFor(OpDelete, nil, nil, key)) + ";"
	case OpUpdate:
		return g.literal(OpUpdate, g.argsFor(OpUpdate, before, bin, key)) + ";"
	default:
		return g.literal(OpInsert, g.argsFor(OpInsert, before, bin, nil)) + ";"
	}
}

// oneOutcome is the verdict of one statement.
type oneOutcome struct {
	applied  bool
	noop     bool
	detail   string
	rollback string
}

type execFunc func(ctx context.Context, args ...any) (int64, error)

// appliedRow pairs an action with the verdict of its (committed) statement.
type appliedRow struct {
	a  syncAction
	oc oneOutcome
}

// applyOne runs the safeguards of one action and, if they pass, the
// statement: the value is read back from the source, and the destination row
// must still look exactly as it did when it was compared.
func (x *syncer) applyOne(ctx context.Context, exec execFunc, g *group, a *syncAction,
	srcRows map[string][]any, srcBin []bool, dstRows map[string][]any, dstBin []bool) (oneOutcome, error) {
	code := bindCode(a.binds, g.keyNorms)
	preImage := a.rd.RightHash
	if g.dir == R2L {
		preImage = a.rd.LeftHash
	}
	tgt := dstRows[code]
	// changed reports whether the destination row no longer matches its
	// compare-time fingerprint.
	changed := func() bool {
		return !x.cfg.NoRecheck && g.fingerprintOf(tgt) != preImage
	}
	switch g.op {
	case OpDelete:
		if tgt == nil {
			return oneOutcome{noop: true, detail: "target row no longer exists"}, nil
		}
		if changed() {
			return oneOutcome{detail: "target row changed since the compare"}, nil
		}
		n, err := exec(ctx, g.keyArgs(a.binds)...)
		if err != nil {
			return oneOutcome{}, err
		}
		if n == 0 {
			return oneOutcome{detail: "target row no longer exists"}, nil
		}
		return oneOutcome{applied: true, rollback: inverseSQL(g, tgt, dstBin, a.binds)}, nil
	case OpUpdate:
		src := srcRows[code]
		if src == nil {
			return oneOutcome{noop: true, detail: "source row no longer exists"}, nil
		}
		if tgt == nil {
			return oneOutcome{detail: "target row no longer exists"}, nil
		}
		if !g.differs(src, tgt) {
			// The wanted values are there, whoever put them there (a previous
			// sync, say): re-applying is a no-op, not a conflict.
			return oneOutcome{noop: true, detail: "rows are already identical"}, nil
		}
		if changed() {
			return oneOutcome{detail: "target row changed since the compare"}, nil
		}
		n, err := exec(ctx, g.args(src, srcBin, a.binds)...)
		if err != nil {
			return oneOutcome{}, err
		}
		if n == 0 {
			// The row was there (locked) and the statement succeeded: the
			// database already holds these values.
			return oneOutcome{noop: true, detail: "rows are already identical to the database"}, nil
		}
		return oneOutcome{applied: true, rollback: inverseSQL(g, tgt, dstBin, a.binds)}, nil
	default: // INSERT
		src := srcRows[code]
		if src == nil {
			return oneOutcome{noop: true, detail: "source row no longer exists"}, nil
		}
		if tgt != nil {
			if !g.differs(src, tgt) {
				return oneOutcome{noop: true, detail: "row already exists and is identical"}, nil
			}
			return oneOutcome{detail: "a different row with this key already exists on the target"}, nil
		}
		if _, err := exec(ctx, g.args(src, srcBin, a.binds)...); err != nil {
			return oneOutcome{}, err
		}
		return oneOutcome{applied: true, rollback: inverseSQL(g, nil, nil, a.binds)}, nil
	}
}

// execBatch applies one batch in a single transaction. Each statement runs
// under a savepoint so skip_row can drop the failing row and keep the rest;
// with the default stop policy one failure rolls the whole batch back.
func (x *syncer) execBatch(ctx context.Context, g *group, batch []syncAction) error {
	res := x.result(g.tbl.rec.TableKey, g.dir)
	binds := batchBinds(batch)
	var (
		srcRows map[string][]any
		srcBin  []bool
	)
	if g.op != OpDelete {
		rows, types, err := lookupOn(ctx, g.src.DB, g.src, g.srcRef, binds, g.keyNorms, false)
		if err != nil {
			return err
		}
		srcRows, srcBin = rows, g.binaryOf(types)
	}
	tx, err := g.sess.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op once committed

	// The destination rows are read inside the write transaction, locked for
	// UPDATE/DELETE, so the recheck and the statement are atomic.
	dstRows, types, err := lookupOn(ctx, tx, g.dst, g.dstRef, binds, g.keyNorms, g.op != OpInsert)
	if err != nil {
		return err
	}
	dstBin := g.binaryOf(types)
	stmt, err := tx.PrepareContext(ctx, g.stmtSQL)
	if err != nil {
		return fmt.Errorf("prepare [%s]: %w", g.stmtSQL, err)
	}
	defer stmt.Close()

	var applied []appliedRow
	for i := range batch {
		a := &batch[i]
		_, spErr := tx.ExecContext(ctx, "SAVEPOINT owl_sp")
		oc, err := x.applyOne(ctx, affectedExec(stmt.ExecContext), g, a, srcRows, srcBin, dstRows, dstBin)
		if err != nil {
			if spErr == nil {
				_, _ = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT owl_sp")
			}
			x.cfg.Logger.Warn("sync statement failed",
				zap.String("table", g.tbl.rec.TableKey), zap.String("op", g.op),
				zap.String("key", a.rd.KeyJSON), zap.Error(err))
			_ = x.store.SetSync(ctx, a.rd.ID, SyncFailed, string(g.dir), err.Error(), g.op)
			res.Failed++
			if x.cfg.OnError != "skip_row" {
				// Everything earlier in this transaction rolls back too and
				// stays PENDING for a retry.
				return fmt.Errorf("%s failed on %s for key %s: %w", g.op, g.dstRef.from, a.rd.KeyJSON, err)
			}
			continue
		}
		if spErr == nil {
			_, _ = tx.ExecContext(ctx, "RELEASE SAVEPOINT owl_sp")
		}
		applied = append(applied, appliedRow{*a, oc})
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit %s on %s: %w", g.op, g.dstRef.from, err)
	}
	x.record(ctx, g, applied)
	return nil
}

// record persists the verdicts of a committed batch and appends the undo of
// what it changed to the rollback script.
func (x *syncer) record(ctx context.Context, g *group, applied []appliedRow) {
	res := x.result(g.tbl.rec.TableKey, g.dir)
	var rollback []string
	for _, d := range applied {
		switch {
		case d.oc.applied:
			switch g.op {
			case OpInsert:
				res.Applied.Inserts++
			case OpUpdate:
				res.Applied.Updates++
			case OpDelete:
				res.Applied.Deletes++
			}
			_ = x.store.SetSync(ctx, d.a.rd.ID, SyncSynced, string(g.dir), "", g.op)
			if !x.cfg.NoBackup {
				rollback = append(rollback, d.oc.rollback)
			}
		case d.oc.noop:
			res.Noops++
			_ = x.store.SetSync(ctx, d.a.rd.ID, SyncNoop, string(g.dir), d.oc.detail, g.op)
		default:
			res.Conflicts++
			_ = x.store.SetSync(ctx, d.a.rd.ID, SyncConflict, string(g.dir), d.oc.detail, g.op)
		}
	}
	if len(rollback) > 0 {
		if err := x.writeLines(x.file(g, "rollback"), rollback); err != nil {
			// The statements are committed: the run stops rather than go on
			// losing their undo.
			x.cfg.Logger.Error("write rollback file: the undo of committed statements is missing", zap.Error(err))
			x.bailed(fmt.Errorf("the statements of this batch are committed but their undo could not be written: %w", err))
		}
	}
}

// scriptBatch is the non-executing twin of execBatch: the same safeguards
// decide every row, applied ones are written as literal SQL.
func (x *syncer) scriptBatch(ctx context.Context, g *group, batch []syncAction) error {
	binds := batchBinds(batch)
	var (
		srcRows map[string][]any
		srcBin  []bool
	)
	if g.op != OpDelete {
		rows, types, err := lookupOn(ctx, g.src.DB, g.src, g.srcRef, binds, g.keyNorms, false)
		if err != nil {
			return err
		}
		srcRows, srcBin = rows, g.binaryOf(types)
	}
	dstRows, types, err := lookupOn(ctx, g.dst.DB, g.dst, g.dstRef, binds, g.keyNorms, false)
	if err != nil {
		return err
	}
	dstBin := g.binaryOf(types)
	if err := x.syncSection(ctx, g); err != nil {
		return err
	}
	begin, commit := transactionWords(g.dst.Family)
	var out []string
	if begin != "" {
		out = append(out, begin)
	}
	var rollback []string
	for i := range batch {
		a := &batch[i]
		var line string
		record := func(_ context.Context, args ...any) (int64, error) {
			line = g.literal(g.op, args)
			return 1, nil
		}
		oc, err := x.applyOne(ctx, record, g, a, srcRows, srcBin, dstRows, dstBin)
		if err != nil {
			return err
		}
		switch {
		case oc.applied:
			out = append(out, line+";")
			if !x.cfg.NoBackup {
				rollback = append(rollback, oc.rollback)
			}
		case oc.noop:
			out = append(out, fmt.Sprintf("-- [NOOP] %s: %s", a.rd.KeyJSON, oc.detail))
		default:
			out = append(out, fmt.Sprintf("-- [CONFLICT] %s: %s", a.rd.KeyJSON, oc.detail))
		}
	}
	if commit != "" {
		out = append(out, commit)
	}
	if err := x.writeLines(x.file(g, "sync"), out); err != nil {
		return err
	}
	if len(rollback) > 0 {
		return x.writeLines(x.file(g, "rollback"), rollback)
	}
	return nil
}

// applyNewer resolves merge rows whose winner is the newer row: both sides
// are read back and the NewerColumn decides the direction row by row.
func (x *syncer) applyNewer(ctx context.Context, st *syncTable, acts []syncAction) error {
	col := strings.ToLower(strings.TrimSpace(x.req.NewerColumn))
	pos := -1
	for i, name := range st.tc.left.Columns {
		if strings.ToLower(name) == col {
			pos = i
			break
		}
	}
	if pos < 0 {
		return fmt.Errorf("newer_column %q is not among the compared columns of %s", x.req.NewerColumn, st.rec.TableKey)
	}
	res := x.result(st.rec.TableKey, Merge)
	binds := batchBinds(acts)
	lrows, _, err := lookupOn(ctx, x.req.Left.DB, x.req.Left, st.tc.left, binds, st.tc.keyNorms, false)
	if err != nil {
		return err
	}
	rrows, _, err := lookupOn(ctx, x.req.Right.DB, x.req.Right, st.tc.right, binds, st.tc.keyNorms, false)
	if err != nil {
		return err
	}
	var l2r, r2l []syncAction
	for _, a := range acts {
		code := bindCode(a.binds, st.tc.keyNorms)
		lv, rv := lrows[code], rrows[code]
		if lv == nil || rv == nil {
			res.Conflicts++
			_ = x.store.SetSync(ctx, a.rd.ID, SyncConflict, string(Merge), "a side of the row no longer exists", OpUpdate)
			continue
		}
		cmp, ok := recency(lv[pos], rv[pos])
		if !ok {
			res.Conflicts++
			_ = x.store.SetSync(ctx, a.rd.ID, SyncConflict, string(Merge),
				fmt.Sprintf("cannot tell which row is newer: %s is equal or unreadable on both sides", x.req.NewerColumn), OpUpdate)
			continue
		}
		a.dir = L2R
		if cmp < 0 { // the right row is newer: it wins
			a.dir = R2L
			r2l = append(r2l, a)
		} else {
			l2r = append(l2r, a)
		}
	}
	if err := x.applyGroup(ctx, st, l2r, OpUpdate, L2R); err != nil {
		return err
	}
	return x.applyGroup(ctx, st, r2l, OpUpdate, R2L)
}

// recency compares two values of the newer column: positive when a is the
// later one, negative when b is, zero when equal. ok is false when the two
// cannot be ordered.
func recency(a, b any) (int, bool) {
	if a == nil || b == nil {
		return 0, false
	}
	ta, aIsTime := a.(time.Time)
	tb, bIsTime := b.(time.Time)
	if aIsTime && bIsTime {
		switch {
		case ta.After(tb):
			return 1, true
		case ta.Before(tb):
			return -1, true
		default:
			return 0, false
		}
	}
	ra, aok := rational(a)
	rb, bok := rational(b)
	if aok && bok {
		return ra.Cmp(rb), true
	}
	sa, aok := textOf(a)
	sb, bok := textOf(b)
	if aok && bok {
		switch strings.Compare(sa, sb) { // ISO dates/timestamps order as text
		case 1:
			return 1, true
		case -1:
			return -1, true
		}
		return 0, false
	}
	return 0, false
}

// rational parses a numeric value (int, float, decimal text) exactly.
func rational(v any) (*big.Rat, bool) {
	var s string
	switch x := v.(type) {
	case int64:
		return new(big.Rat).SetInt64(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, false
		}
		return new(big.Rat).SetFloat64(x), true
	case string:
		s = x
	case []byte:
		s = string(x)
	default:
		return nil, false
	}
	if d, ok := normalizeDecimal(s); ok {
		if r, ok := new(big.Rat).SetString(d); ok {
			return r, true
		}
	}
	return nil, false
}

// textOf renders a value as text when it is textual.
func textOf(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case []byte:
		return string(x), true
	}
	return "", false
}

// applyGroup runs one (table, operation, direction) unit in batches.
func (x *syncer) applyGroup(ctx context.Context, st *syncTable, acts []syncAction, op string, dir Direction) error {
	if len(acts) == 0 || x.stopped {
		return nil
	}
	g := x.group(st, op, dir)
	tableKey := st.rec.TableKey
	ev := SyncEvent{TableKey: tableKey, Op: op, Direction: dir, Total: int64(len(acts))}
	x.progress(ev)
	scripting := strings.TrimSpace(x.req.SQLOut) != ""
	if !scripting {
		sess, closeSession, err := x.openSession(ctx, g.dst, g.schema, g.table)
		if err != nil {
			return err
		}
		defer closeSession()
		g.sess = sess
	}
	x.noteSynced(g)
	// The event counts this group only: the table result sums every
	// operation already applied to it.
	base := appliedOf(x.result(tableKey, dir))
	baseConflicts, baseFailed := x.result(tableKey, dir).Conflicts, x.result(tableKey, dir).Failed
	for start := 0; start < len(acts); start += x.cfg.BatchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(start+x.cfg.BatchSize, len(acts))
		var err error
		if scripting {
			err = x.scriptBatch(ctx, g, acts[start:end])
		} else {
			err = x.execBatch(ctx, g, acts[start:end])
		}
		if err != nil {
			return err
		}
		if x.stopped {
			return x.stopErr
		}
		ev.Done = int64(end)
		r := x.result(tableKey, dir)
		ev.Applied = appliedOf(r) - base
		ev.Conflicts, ev.Failed = r.Conflicts-baseConflicts, r.Failed-baseFailed
		x.progress(ev)
	}
	return nil
}

// noteSynced remembers that the run writes to a table, for the scripts'
// guards.
func (x *syncer) noteSynced(g *group) {
	side := g.dir.Destination()
	for _, t := range x.synced[side] {
		if t.schema == g.schema && t.table == g.table {
			return
		}
	}
	x.synced[side] = append(x.synced[side], guardedTable{ep: g.dst, schema: g.schema, table: g.table})
}

// appliedOf sums the statements a table result applied.
func appliedOf(r *SyncTableResult) int64 {
	return r.Applied.Inserts + r.Applied.Updates + r.Applied.Deletes
}

func (x *syncer) progress(ev SyncEvent) {
	if x.cfg.Progress != nil {
		x.cfg.Progress(ev)
	}
}

// ── sessions, guards, ordering ──

// execer is a pool, a pinned connection or (for reads) a transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// openSession returns the executor for a table. Session-level guards need a
// pinned connection, so one is taken (and the guards applied) only when the
// request asks for them.
func (x *syncer) openSession(ctx context.Context, ep *Endpoint, schema, table string) (execer, func(), error) {
	if !x.cfg.DisableConstraints && !x.cfg.DisableTriggers {
		return ep.DB, func() {}, nil
	}
	conn, err := ep.DB.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	disable, enable := guardStatements(ctx, conn, ep, schema, table, &x.cfg)
	cleanup := func() {
		undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		for _, s := range enable {
			if _, err := conn.ExecContext(undoCtx, s); err != nil {
				x.cfg.Logger.Warn("re-enable guard", zap.String("sql", s), zap.Error(err))
			}
		}
		_ = conn.Close()
	}
	for _, s := range disable {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			x.cfg.Logger.Warn("guard statement failed; the sync continues without it",
				zap.String("sql", s), zap.Error(err))
		}
	}
	return conn, cleanup, nil
}

// guardStatements renders the statements that relax a table for the sync
// and the ones that restore it, as far as the database allows.
func guardStatements(ctx context.Context, conn execer, ep *Endpoint, schema, table string, cfg *SyncConfig) (disable, enable []string) {
	full := ep.qualifiedName(schema, table)
	switch ep.Family {
	case "mysql":
		if cfg.DisableConstraints {
			disable = append(disable, "SET FOREIGN_KEY_CHECKS=0")
			enable = append(enable, "SET FOREIGN_KEY_CHECKS=1")
		}
	case "oracle":
		if cfg.DisableTriggers {
			disable = append(disable, "ALTER TABLE "+full+" DISABLE ALL TRIGGERS")
			enable = append(enable, "ALTER TABLE "+full+" ENABLE ALL TRIGGERS")
		}
		if cfg.DisableConstraints {
			for _, name := range oracleFKConstraints(ctx, conn, ep, schema, table) {
				disable = append(disable, "ALTER TABLE "+full+" DISABLE CONSTRAINT "+ep.quote(name))
				enable = append(enable, "ALTER TABLE "+full+" ENABLE CONSTRAINT "+ep.quote(name))
			}
		}
	case "sqlite3":
		if cfg.DisableConstraints {
			disable = append(disable, "PRAGMA foreign_keys=OFF")
			enable = append(enable, "PRAGMA foreign_keys=ON")
		}
	default: // PostgreSQL family; foreign keys are triggers there too
		if cfg.DisableConstraints || cfg.DisableTriggers {
			disable = append(disable, "ALTER TABLE "+full+" DISABLE TRIGGER ALL")
			enable = append(enable, "ALTER TABLE "+full+" ENABLE TRIGGER ALL")
		}
	}
	return disable, enable
}

// oracleFKConstraints lists the foreign-key constraints of an Oracle table.
func oracleFKConstraints(ctx context.Context, conn execer, ep *Endpoint, schema, table string) []string {
	b := &bindSeq{ep: ep}
	q := "SELECT constraint_name FROM all_constraints WHERE owner = UPPER(" + b.tok() + ") AND table_name = UPPER(" + b.tok() + ") AND constraint_type = 'R'"
	rows, err := conn.QueryContext(ctx, q, b.args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil {
			names = append(names, name)
		}
	}
	return names
}

// fkEdges lists the foreign-key edges (child, parent) of the endpoint's
// schema as lower-cased "schema.table" names. Best effort: an unreadable
// catalog simply yields no ordering.
func fkEdges(ctx context.Context, ep *Endpoint) [][2]string {
	b := &bindSeq{ep: ep}
	// scope narrows the catalog to the configured schema.
	scope := ""
	if s := strings.TrimSpace(ep.Schema); s != "" {
		scope = b.add(s)
	}
	var q string
	switch ep.Family {
	case "mysql":
		q = "SELECT TABLE_SCHEMA, TABLE_NAME, REFERENCED_TABLE_SCHEMA, REFERENCED_TABLE_NAME FROM information_schema.KEY_COLUMN_USAGE WHERE REFERENCED_TABLE_NAME IS NOT NULL"
		if scope != "" {
			q += " AND TABLE_SCHEMA = " + scope
		}
	case "oracle":
		q = "SELECT c.owner, c.table_name, r.owner, r.table_name FROM all_constraints c JOIN all_constraints r ON c.r_owner = r.owner AND c.r_constraint_name = r.constraint_name WHERE c.constraint_type = 'R'"
		if scope != "" {
			q += " AND c.owner = UPPER(" + scope + ")"
		}
	case "postgres":
		q = "SELECT cn.nspname, cc.relname, pn.nspname, pc.relname FROM pg_constraint c JOIN pg_class cc ON cc.oid = c.conrelid JOIN pg_namespace cn ON cn.oid = cc.relnamespace JOIN pg_class pc ON pc.oid = c.confrelid JOIN pg_namespace pn ON pn.oid = pc.relnamespace WHERE c.contype = 'f'"
		if scope != "" {
			q += " AND cn.nspname = " + scope
		}
	case "sqlite3":
		// SQLite reports its tables under the "main" schema.
		rows, err := ep.DB.QueryContext(ctx, `SELECT m.name, p."table" FROM sqlite_master m, pragma_foreign_key_list(m.name) p WHERE m.type = 'table'`)
		if err != nil {
			return nil
		}
		defer rows.Close()
		var edges [][2]string
		for rows.Next() {
			var child, parent string
			if err := rows.Scan(&child, &parent); err != nil {
				continue
			}
			edges = append(edges, [2]string{"main." + strings.ToLower(child), "main." + strings.ToLower(parent)})
		}
		return edges
	default:
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rows, err := ep.DB.QueryContext(ctx, q, b.args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var edges [][2]string
	for rows.Next() {
		var cs, ct, ps, pt string
		if err := rows.Scan(&cs, &ct, &ps, &pt); err != nil {
			continue
		}
		edges = append(edges, [2]string{strings.ToLower(cs + "." + ct), strings.ToLower(ps + "." + pt)})
	}
	return edges
}

// fkOrder sorts table keys so that parents precede children (or the
// reverse), following the foreign-key edges between the selected tables.
// Tables caught in a cycle keep their input order at the end of that
// ordering. Tables no edge links to another selected table are left out of
// it and keep the plan order: with no foreign-key information at all, the
// plan order stands.
func fkOrder(edges [][2]string, keys []string, reverse bool) []string {
	original := make(map[string]string, len(keys))
	for _, k := range keys {
		original[strings.ToLower(k)] = k
	}
	children := make(map[string][]string)
	degree := make(map[string]int)
	linked := make(map[string]bool, len(keys))
	for _, e := range edges {
		child, parent := e[0], e[1]
		_, childIn := original[child]
		_, parentIn := original[parent]
		if !childIn || !parentIn || child == parent {
			continue
		}
		linked[child], linked[parent] = true, true
		if !slices.Contains(children[parent], child) {
			children[parent] = append(children[parent], child)
			degree[child]++
		}
	}
	var queue []string
	for low := range original {
		if degree[low] == 0 && linked[low] {
			queue = append(queue, low)
		}
	}
	sort.Strings(queue)
	var order, loose []string
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		order = append(order, n)
		for _, c := range children[n] {
			if degree[c]--; degree[c] == 0 {
				queue = append(queue, c)
			}
		}
		sort.Strings(queue)
	}
	seen := make(map[string]bool, len(order))
	for _, n := range order {
		seen[n] = true
	}
	for _, k := range keys {
		low := strings.ToLower(k)
		if seen[low] {
			continue
		}
		if linked[low] {
			order = append(order, low) // a cycle: input order, after everything it depends on
		} else {
			loose = append(loose, low)
		}
	}
	if reverse {
		for i, j := 0, len(order)-1; i < j; i, j = i+1, j-1 {
			order[i], order[j] = order[j], order[i]
		}
	}
	order = append(order, loose...)
	out := make([]string, len(order))
	for i, low := range order {
		out[i] = original[low]
	}
	return out
}

// ── small helpers ──

func batchBinds(batch []syncAction) [][]any {
	out := make([][]any, len(batch))
	for i := range batch {
		out[i] = batch[i].binds
	}
	return out
}

// binaryOf marks the positions of a select list whose values go back into
// the database as bytes: a binary column (whatever name the driver reports
// for it — Oracle calls a BLOB "OCIBlobLocator"), a type the driver delivers
// as raw bytes, and MySQL's BIT, whose bytes are a bit pattern rather than
// text. Everything else that arrives as []byte is text (DECIMAL, DATETIME,
// JSON, UUID, ... travel as text) and is bound as such.
func (g *group) binaryOf(typeNames []string) []bool {
	out := make([]bool, len(typeNames))
	for i, t := range typeNames {
		name := strings.ToUpper(strings.TrimSpace(t))
		binary := isBinaryTypeName(name)
		if i < len(g.norms) {
			binary = binary || isBinary(g.norms[i].base)
		}
		out[i] = binary || (g.dst.Family == "mysql" && name == "BIT")
	}
	return out
}

func isBinaryTypeName(name string) bool {
	switch name {
	case "BLOB", "TINYBLOB", "MEDIUMBLOB", "LONGBLOB", "BYTEA", "RAW", "LONG RAW", "BINARY",
		"VARBINARY", "BINARY VARYING", "IMAGE", "BINARY LARGE OBJECT",
		// MySQL hands spatial values back as WKB bytes
		"GEOMETRY", "POINT", "LINESTRING", "POLYGON", "MULTIPOINT", "MULTILINESTRING", "MULTIPOLYGON", "GEOMETRYCOLLECTION":
		return true
	}
	return false
}

// affectedExec adapts a statement executor to the "rows affected" verdict.
func affectedExec(exec func(ctx context.Context, args ...any) (sql.Result, error)) execFunc {
	return func(ctx context.Context, args ...any) (int64, error) {
		res, err := exec(ctx, args...)
		if err != nil {
			return 0, err
		}
		if res == nil {
			return 1, nil
		}
		n, _ := res.RowsAffected()
		return n, nil
	}
}
