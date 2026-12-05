package diff

import (
	"context"
	"fmt"
	"strings"

	"go.uber.org/zap"

	"github.com/cangyunye/go-owl-migrate/internal/dialect"
)

// Direction names the database a difference is applied to.
type Direction string

const (
	// L2R makes the right database equal to the left one.
	L2R Direction = "l2r"
	// R2L makes the left database equal to the right one.
	R2L Direction = "r2l"
	// Merge inserts the rows missing on either side and resolves value
	// differences with the conflict policy. It never deletes.
	Merge Direction = "merge"
)

// Destination maps a direction to the side that gets written.
func (d Direction) Destination() Side {
	if d == R2L {
		return Left
	}
	return Right
}

// Sync operations.
const (
	OpInsert = "INSERT"
	OpUpdate = "UPDATE"
	OpDelete = "DELETE"
)

// Conflict policies of merge mode.
const (
	ConflictLeft  = "left"  // left value wins
	ConflictRight = "right" // right value wins
	ConflictNewer = "newer" // the row with the later NewerColumn wins
)

// dirNewer marks a MODIFIED row whose direction is decided when both rows
// are read back (merge + newer).
const dirNewer Direction = "newer"

// SyncConfig holds the safeguards of the sync stage.
type SyncConfig struct {
	// AllowDelete is off by default: deletes are then skipped and counted.
	AllowDelete bool
	// NoRecheck skips the pre-image check before an UPDATE/DELETE.
	NoRecheck bool
	// NoBackup skips the rollback SQL of overwritten/deleted rows.
	NoBackup bool
	// BatchSize is the number of statements per transaction (default 500).
	BatchSize int
	// OnError: stop (default) | skip_row.
	OnError string
	// DisableConstraints / DisableTriggers relax the destination while a
	// table is synced (session or table level, as the database allows).
	DisableConstraints bool
	DisableTriggers    bool
	// Progress receives per-batch progress events.
	Progress func(SyncEvent)
	// Logger is the structured logger; a no-op logger is used when nil.
	Logger *zap.Logger
}

// SyncEvent reports the progress of one operation group.
type SyncEvent struct {
	TableKey  string
	Op        string
	Direction Direction
	Done      int64
	Total     int64
	Applied   int64
	Conflicts int64
	Failed    int64
}

// TableScope selects the stored differences of one table.
type TableScope struct {
	// Table is the left "SCHEMA.TABLE" key.
	Table string `json:"table"`
	// Types filters by difference type; empty = every type.
	Types []DiffType `json:"types,omitempty"`
	// RowIDs selects individual differences; empty = every row.
	RowIDs []int64 `json:"row_ids,omitempty"`
	// Direction overrides the request direction for this selection.
	Direction Direction `json:"direction,omitempty"`
}

// SyncSelection is what a sync applies. It is always explicit: an empty
// selection never means "everything" — that is Selection.All. Its JSON is
// what `diff sync --selection <file>` reads.
type SyncSelection struct {
	Tables []TableScope `json:"tables,omitempty"`
	All    bool         `json:"all,omitempty"`
	// PendingOnly leaves out the differences a previous sync already applied
	// or found identical (SYNCED, NOOP). A client that selects whole tables
	// would otherwise count the finished rows again.
	PendingOnly bool `json:"pending_only,omitempty"`
}

// SyncRequest describes one sync run.
type SyncRequest struct {
	Store       *Store
	Left, Right *Endpoint
	Direction   Direction
	// Conflict is the merge policy for value differences: left | right |
	// newer (with NewerColumn).
	Conflict    string
	NewerColumn string
	Selection   SyncSelection
	Config      SyncConfig
	// DryRun only resolves the plan; no database is touched.
	DryRun bool
	// SQLOut writes reviewable SQL scripts (plus rollback scripts) into
	// this directory instead of executing anything.
	SQLOut string
	// BackupDir, when set, receives the rollback SQL of an executing sync.
	// It defaults to the directory of the diff database.
	BackupDir string
}

// SyncTotals count statements.
type SyncTotals struct {
	Selected       int64 `json:"selected"`
	Inserts        int64 `json:"inserts"`
	Updates        int64 `json:"updates"`
	Deletes        int64 `json:"deletes"`
	SkippedDeletes int64 `json:"skipped_deletes"`
}

// SyncTablePlan previews the statements of one table.
type SyncTablePlan struct {
	TableKey       string    `json:"table_key"`
	Direction      Direction `json:"direction"`
	LeftTable      string    `json:"left_table"`
	RightTable     string    `json:"right_table"`
	Selected       int64     `json:"selected"`
	Inserts        int64     `json:"inserts"`
	Updates        int64     `json:"updates"`
	Deletes        int64     `json:"deletes"`
	SkippedDeletes int64     `json:"skipped_deletes"`
	Notices        []string  `json:"notices,omitempty"`
}

// SyncTableResult is the outcome of one table.
type SyncTableResult struct {
	TableKey  string     `json:"table_key"`
	Direction Direction  `json:"direction"`
	Applied   SyncTotals `json:"applied"`
	Noops     int64      `json:"noops"`
	Conflicts int64      `json:"conflicts"`
	Failed    int64      `json:"failed"`
	Error     string     `json:"error,omitempty"`
}

// SyncResult is the outcome of a sync run (or of its dry run). Plan is what
// the request resolves to; Applied/Noops/Conflicts/Failed count what really
// happened against the databases.
type SyncResult struct {
	DryRun    bool              `json:"dry_run"`
	SQLOnly   bool              `json:"sql_only"`
	Plan      SyncPlan          `json:"plan"`
	Tables    []SyncTableResult `json:"tables,omitempty"`
	Applied   SyncTotals        `json:"applied"`
	Noops     int64             `json:"noops"`
	Conflicts int64             `json:"conflicts"`
	Failed    int64             `json:"failed"`
	// SQLFiles / RollbackFiles are the run's scripts (one per direction)
	// and undo files (one per destination side). A rollback file executes
	// top to bottom.
	SQLFiles      []string `json:"sql_files,omitempty"`
	RollbackFiles []string `json:"rollback_files,omitempty"`
	Warnings      []string `json:"warnings,omitempty"`
	Error         string   `json:"error,omitempty"`
}

// syncAction is one resolved statement.
type syncAction struct {
	rd  RowDiff
	op  string
	dir Direction
	// binds is the typed key of the row (decoded from the compare record).
	binds []any
	// refused marks a delete that allow_delete did not permit; the run
	// records it as SKIPPED and never executes it.
	refused bool
}

// syncTablePlan is the resolved work of one table.
type syncTablePlan struct {
	SyncTablePlan
	acts []syncAction
	rec  *tableRecord
}

// PlanSync resolves a selection into statements without touching any
// database.
func PlanSync(ctx context.Context, req *SyncRequest) (*SyncPlan, []syncTablePlan, error) {
	switch req.Direction {
	case L2R, R2L, Merge:
	default:
		return nil, nil, fmt.Errorf("invalid sync direction %q: choose l2r, r2l or merge", req.Direction)
	}
	conflict := req.Conflict
	if conflict == "" {
		conflict = ConflictLeft
	}
	if req.Direction == Merge {
		switch conflict {
		case ConflictLeft, ConflictRight:
		case ConflictNewer:
			if strings.TrimSpace(req.NewerColumn) == "" {
				return nil, nil, fmt.Errorf("merge conflict policy %q needs the newer_column", ConflictNewer)
			}
		default:
			return nil, nil, fmt.Errorf("invalid merge conflict policy %q: choose left, right or newer", conflict)
		}
	}
	if !req.Selection.All && len(req.Selection.Tables) == 0 {
		return nil, nil, fmt.Errorf("the sync selection is empty")
	}
	recs, err := req.Store.ListTables(ctx)
	if err != nil {
		return nil, nil, err
	}
	scopes := make(map[string]*TableScope, len(req.Selection.Tables))
	for i := range req.Selection.Tables {
		scopes[req.Selection.Tables[i].Table] = &req.Selection.Tables[i]
	}
	var (
		plan   SyncPlan
		tables []syncTablePlan
	)
	for i := range recs {
		rec := &recs[i]
		scope, selected := scopes[rec.TableKey]
		if !req.Selection.All && !selected {
			continue
		}
		if scope == nil {
			scope = &TableScope{}
		}
		tp := syncTablePlan{SyncTablePlan: SyncTablePlan{
			TableKey: rec.TableKey, LeftTable: rec.LeftTable, RightTable: rec.RightTable,
			Direction: firstNonEmpty(scope.Direction, req.Direction),
		}}
		if rec.Truncated {
			tp.Notices = append(tp.Notices, "the compare capped the stored differences of this table; only the listed ones can be synced here — compare again after syncing")
		}
		switch rec.Status {
		case StatusPending, StatusInterrupted, StatusFailed:
			tp.Notices = append(tp.Notices, "the compare did not finish this table: only the differences it found so far are known")
		}
		rowDir := firstNonEmpty(scope.Direction, req.Direction)
		resolve := func(rd RowDiff) error {
			op, dir, refused := resolveAction(rd, rowDir, conflict, req.Config.AllowDelete)
			if op == "" {
				return nil
			}
			if refused {
				// Kept in the plan so the run marks it SKIPPED explicitly.
				tp.SkippedDeletes++
				plan.SkippedDeletes++
				tp.acts = append(tp.acts, syncAction{rd: rd, op: op, dir: dir, refused: true})
				return nil
			}
			binds, err := decodeCursor(rd.KeyBind)
			if err != nil {
				return fmt.Errorf("row %d of %s has an unreadable key: %w", rd.ID, rec.TableKey, err)
			}
			tp.Selected++
			plan.Selected++
			switch op {
			case OpInsert:
				tp.Inserts++
				plan.Inserts++
			case OpUpdate:
				tp.Updates++
				plan.Updates++
			case OpDelete:
				tp.Deletes++
				plan.Deletes++
			}
			tp.acts = append(tp.acts, syncAction{rd: rd, op: op, dir: dir, binds: binds})
			return nil
		}
		err := req.Store.EachRow(ctx, rec.TableKey, scope.Types, func(rd RowDiff) error {
			if len(scope.RowIDs) > 0 && !containsID(scope.RowIDs, rd.ID) {
				return nil
			}
			if req.Selection.PendingOnly && (rd.SyncStatus == SyncSynced || rd.SyncStatus == SyncNoop) {
				return nil
			}
			return resolve(rd)
		})
		if err != nil {
			return nil, nil, err
		}
		if tp.Selected == 0 && tp.SkippedDeletes == 0 {
			continue
		}
		tp.rec = rec
		tables = append(tables, tp)
		plan.Tables = append(plan.Tables, tp.SyncTablePlan)
	}
	return &plan, tables, nil
}

// SyncPlan is the aggregate preview of a request.
type SyncPlan struct {
	SyncTotals
	Tables []SyncTablePlan `json:"tables"`
}

func firstNonEmpty(a, b Direction) Direction {
	if a != "" {
		return a
	}
	return b
}

func containsID(ids []int64, id int64) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// resolveAction maps one difference to the statement the direction needs.
func resolveAction(rd RowDiff, dir Direction, conflict string, allowDelete bool) (op string, actDir Direction, refused bool) {
	switch dir {
	case Merge:
		switch rd.DiffType {
		case OnlyLeft:
			return OpInsert, L2R, false
		case OnlyRight:
			return OpInsert, R2L, false
		}
		switch conflict {
		case ConflictRight:
			return OpUpdate, R2L, false
		case ConflictNewer:
			return OpUpdate, dirNewer, false
		default:
			return OpUpdate, L2R, false
		}
	}
	// L2R / R2L: the destination is made equal to the source.
	if dir == R2L { // swap the roles of the two types
		if rd.DiffType == OnlyLeft {
			return OpDelete, dir, !allowDelete
		}
		if rd.DiffType == OnlyRight {
			return OpInsert, dir, false
		}
		return OpUpdate, dir, false
	}
	switch rd.DiffType {
	case OnlyLeft:
		return OpInsert, dir, false
	case OnlyRight:
		return OpDelete, dir, !allowDelete
	}
	return OpUpdate, dir, false
}

// splitQualified splits "SCHEMA.TABLE" on the first dot.
func splitQualified(s string) (schema, table string) {
	if i := strings.IndexByte(s, '.'); i >= 0 {
		return s[:i], s[i+1:]
	}
	return "", s
}

// syncTable binds a stored table record to the live endpoints with the
// exact comparison rules (select list, logical types, normalization) the
// compare used.
type syncTable struct {
	rec *tableRecord
	tc  *tableCtx
	// cmp is the number of leading select-list positions the comparison
	// covered; the positions after them are carried columns.
	cmp int
}

// newSyncTable rebuilds the comparison context of a stored table.
func newSyncTable(rec *tableRecord, l, r *Endpoint, opts NormalizeOptions) (*syncTable, error) {
	if len(rec.Columns) == 0 {
		return nil, fmt.Errorf("%s: the diff record carries no column list; compare the table again before syncing", rec.TableKey)
	}
	leftNames := make([]string, len(rec.Columns))
	rightNames := make([]string, len(rec.Columns))
	norms := make([]colNorm, len(rec.Columns))
	keyIdx := make([]int, 0, 2)
	var keyLeft, keyRight []string
	for i, c := range rec.Columns {
		leftNames[i], rightNames[i] = c.Left, c.Right
		norms[i] = newColNorm(dialect.LogicalType{Base: dialect.LogicalBase(c.Base)}, c.Cross, opts)
	}
	nKeys := 0
	for _, c := range rec.Columns {
		if c.Key > nKeys {
			nKeys = c.Key
		}
	}
	for k := 1; k <= nKeys; k++ {
		for i, c := range rec.Columns {
			if c.Key == k {
				keyIdx = append(keyIdx, i)
				keyLeft = append(keyLeft, c.Left)
				keyRight = append(keyRight, c.Right)
			}
		}
	}
	keyNorms := make([]colNorm, len(keyIdx))
	for j, p := range keyIdx {
		keyNorms[j] = norms[p]
	}
	ls, lt := splitQualified(rec.LeftTable)
	rs, rt := splitQualified(rec.RightTable)
	leftRef, err := l.newTableRef(ls, lt, leftNames, keyLeft, "")
	if err != nil {
		return nil, err
	}
	rightRef, err := r.newTableRef(rs, rt, rightNames, keyRight, "")
	if err != nil {
		return nil, err
	}
	leftRef.keyBase, rightRef.keyBase = keyBasesOf(keyNorms), keyBasesOf(keyNorms)
	cmp := 0
	for _, c := range rec.Columns {
		if !c.Carried {
			cmp++
		}
	}
	tc := &tableCtx{plan: &TablePlan{TableKey: rec.TableKey}, left: leftRef, right: rightRef,
		norms: norms, keyNorms: keyNorms, compared: make([]string, cmp)}
	return &syncTable{rec: rec, tc: tc, cmp: cmp}, nil
}
