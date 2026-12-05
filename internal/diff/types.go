// Package diff compares the data of two databases table by table and
// reconciles the differences in either direction.
//
// Comparison model: the left database ("基库") drives the scan. Its rows are
// read in compare-key order with keyset pagination (never OFFSET); every
// batch closes a key range (prev, last] and the right side is read over the
// same closed range, so both sides are complete for that range no matter how
// many rows either side holds inside it. Rows are paired by key, never by
// position — that is what keeps inserted/missing rows on either side from
// shifting the windows against each other.
package diff

import (
	"time"

	"go.uber.org/zap"

	"github.com/cangyunye/go-owl-migrate/internal/dialect"
	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
)

// Side identifies one end of a comparison. Left is the driving database, Right
// the database it is compared against.
type Side int

const (
	Left Side = iota
	Right
)

func (s Side) String() string {
	if s == Left {
		return "left"
	}
	return "right"
}

// Other returns the opposite side.
func (s Side) Other() Side {
	if s == Left {
		return Right
	}
	return Left
}

// DiffType classifies one row-level difference.
type DiffType string

const (
	// OnlyLeft: the key exists on the left only.
	OnlyLeft DiffType = "ONLY_LEFT"
	// OnlyRight: the key exists on the right only.
	OnlyRight DiffType = "ONLY_RIGHT"
	// Modified: the key exists on both sides but at least one compared
	// column differs.
	Modified DiffType = "MODIFIED"
)

// AllDiffTypes lists every row-level difference type.
var AllDiffTypes = []DiffType{OnlyLeft, OnlyRight, Modified}

// TableStatus is the outcome of comparing (or declining to compare) a table.
type TableStatus string

const (
	// StatusEqual: every row matched on every compared column.
	StatusEqual TableStatus = "EQUAL"
	// StatusDifferent: at least one row difference was found.
	StatusDifferent TableStatus = "DIFFERENT"
	// StatusSchemaDiff: column definitions differ but the compared data
	// is identical.
	StatusSchemaDiff TableStatus = "SCHEMA_DIFF"
	// StatusOnlyLeft / StatusOnlyRight: the table exists on one side only.
	StatusOnlyLeft  TableStatus = "ONLY_LEFT"
	StatusOnlyRight TableStatus = "ONLY_RIGHT"
	// StatusNoKey: no unique, NOT NULL compare key is available, so rows
	// cannot be identified.
	StatusNoKey TableStatus = "NO_KEY"
	// StatusKeyMismatch: the compare key is not usable on both sides.
	StatusKeyMismatch TableStatus = "KEY_MISMATCH"
	// StatusSkipped: excluded from the run.
	StatusSkipped TableStatus = "SKIPPED"
	// StatusFailed: the comparison aborted with an error.
	StatusFailed TableStatus = "FAILED"
	// StatusPending: planned, not compared yet.
	StatusPending TableStatus = "PENDING"
	// StatusInterrupted: the run stopped before the table finished
	// (resumable from its checkpoint).
	StatusInterrupted TableStatus = "INTERRUPTED"
)

// SyncStatus tracks a row difference through the sync stage.
type SyncStatus string

const (
	SyncPending  SyncStatus = "PENDING"
	SyncSynced   SyncStatus = "SYNCED"
	SyncNoop     SyncStatus = "NOOP"     // recheck found nothing left to do
	SyncSkipped  SyncStatus = "SKIPPED"  // not selected (e.g. delete without allow_delete)
	SyncConflict SyncStatus = "CONFLICT" // the row changed since the compare
	SyncFailed   SyncStatus = "FAILED"
)

// Schema issue kinds reported by the preflight structure comparison.
const (
	IssueTableOnlyLeft   = "TABLE_ONLY_LEFT"
	IssueTableOnlyRight  = "TABLE_ONLY_RIGHT"
	IssueColumnOnlyLeft  = "COLUMN_ONLY_LEFT"
	IssueColumnOnlyRight = "COLUMN_ONLY_RIGHT"
	IssueColumnType      = "COLUMN_TYPE"
	IssueColumnNullable  = "COLUMN_NULLABLE"
	IssueColumnDefault   = "COLUMN_DEFAULT"
	IssueKeyDifferent    = "KEY_DIFFERENT"
	IssueIndexDifferent  = "INDEX_DIFFERENT"
	IssueCollation       = "KEY_COLLATION"
	IssueCharset         = "COLUMN_CHARSET"
	IssueKeyNullable     = "KEY_NULLABLE"
	IssueKeyUnknown      = "KEY_UNKNOWN"
	IssueUserKey         = "KEY_USER"
	IssueNoKey           = "KEY_NONE"
	IssueIgnoredColumn   = "COLUMN_IGNORED"
)

// SchemaIssue is one structural difference between the two sides of a table.
type SchemaIssue struct {
	Kind     string `json:"kind"`
	Severity string `json:"severity"` // error | warn | info
	Column   string `json:"column,omitempty"`
	Left     string `json:"left,omitempty"`
	Right    string `json:"right,omitempty"`
	Message  string `json:"message"`
}

// ColumnPair is one compared column present on both sides.
type ColumnPair struct {
	Name  string
	Left  *md.ColumnDef
	Right *md.ColumnDef
	// Type is the logical type both sides are normalized to.
	Type dialect.LogicalType
	// Cross is true when the two logical bases differ and the values are
	// compared as text.
	Cross bool
}

// TablePlan is the preflight decision for one table pair.
type TablePlan struct {
	// TableKey is the left-side "SCHEMA.TABLE".
	TableKey string
	Left     *md.TableDef
	Right    *md.TableDef
	// KeyColumns is the compare key, empty when no key is usable.
	KeyColumns []string
	// KeyColumnsRight is the same key with the right side's own spelling.
	KeyColumnsRight []string
	// KeySource: user | primary | unique.
	KeySource string
	Columns   []ColumnPair
	Issues    []SchemaIssue
	// Status is final when NoDataCompare is true, otherwise the engine
	// decides between EQUAL / DIFFERENT / SCHEMA_DIFF.
	Status        TableStatus
	NoDataCompare bool
}

// StoredColumn is one select-list position of a compared table: both column
// spellings plus the logical base its values were normalized to. The sync
// stage rebuilds the exact comparison rules from it.
type StoredColumn struct {
	Left  string `json:"l"`
	Right string `json:"r"`
	Base  int    `json:"b"`           // dialect.LogicalBase
	Cross bool   `json:"x,omitempty"` // compared as text
	Key   int    `json:"k,omitempty"` // 1-based compare-key position, 0 = not a key
	// Carried marks a column that exists on both sides but is excluded
	// from the comparison. It is not compared or updated, yet a sync
	// still copies it when it inserts a row (and restores it when it
	// rolls a delete back): ignoring a difference is not dropping data.
	Carried bool `json:"c,omitempty"`
}

// TableSummary is the persisted outcome of one table comparison.
type TableSummary struct {
	TableKey   string      `json:"table_key"`
	LeftTable  string      `json:"left_table"`
	RightTable string      `json:"right_table,omitempty"`
	Status     TableStatus `json:"status"`
	KeyColumns []string    `json:"key_columns,omitempty"`
	// KeyColumnsRight is the compare key with the right side's own column
	// spelling (persisted for the API/UI; not part of the report JSON).
	KeyColumnsRight []string `json:"-"`
	KeySource       string   `json:"key_source,omitempty"`
	ComparedColumns []string `json:"compared_columns,omitempty"`
	// Columns is the compared select list in order (not part of the report
	// JSON; the sync stage needs it).
	Columns      []StoredColumn `json:"-"`
	LeftRows     int64          `json:"left_rows"`
	RightRows    int64          `json:"right_rows"`
	Matched      int64          `json:"matched"`
	OnlyLeft     int64          `json:"only_left"`
	OnlyRight    int64          `json:"only_right"`
	Modified     int64          `json:"modified"`
	DiffStored   int64          `json:"diff_stored"`
	Truncated    bool           `json:"truncated"`
	SchemaIssues []SchemaIssue  `json:"schema_issues,omitempty"`
	Warnings     []string       `json:"warnings,omitempty"`
	DurationMs   int64          `json:"duration_ms"`
	Error        string         `json:"error,omitempty"`
}

// DiffTotal is the number of row differences of a table.
func (t *TableSummary) DiffTotal() int64 {
	return t.OnlyLeft + t.OnlyRight + t.Modified
}

// RowDiff is one stored row-level difference.
type RowDiff struct {
	ID       int64    `json:"id"`
	TableKey string   `json:"table_key"`
	DiffType DiffType `json:"diff_type"`
	KeyJSON  string   `json:"key_json"`
	// KeyBind is the typed, re-bindable encoding of the key (see
	// encodeCursor); it lets the sync and re-verify stages look the row up
	// again on both databases. Not part of the JSON report.
	KeyBind       string         `json:"-"`
	DiffCols      []string       `json:"diff_cols,omitempty"`
	Left          map[string]any `json:"left,omitempty"`
	Right         map[string]any `json:"right,omitempty"`
	LeftHash      string         `json:"left_hash,omitempty"`
	RightHash     string         `json:"right_hash,omitempty"`
	SyncStatus    SyncStatus     `json:"sync_status"`
	SyncDirection string         `json:"sync_direction,omitempty"`
	SyncError     string         `json:"sync_error,omitempty"`
}

// NormalizeOptions control value canonicalization before comparison.
type NormalizeOptions struct {
	// TimePrecision aligns both sides to a fractional-second precision
	// before comparing ("second", "millisecond", "microsecond",
	// "nanosecond"); the empty default compares exactly.
	TimePrecision string
	// TrimCharSpaces strips trailing blanks from CHAR columns.
	TrimCharSpaces bool
	// JSONSemantic compares JSON columns by re-encoded structure instead of
	// raw text.
	JSONSemantic bool
	// FloatEpsilon > 0 compares FLOAT/DOUBLE with a relative tolerance.
	FloatEpsilon float64
}

// Config holds the comparison engine settings.
type Config struct {
	// BatchSize is the keyset batch size on the driving side (default 2000).
	BatchSize int
	// MaxBatchBytes caps the memory held by one in-memory left batch
	// (default 64 MiB); a batch is cut short once it is exceeded.
	MaxBatchBytes int64
	// MaxWorkers is the number of tables compared concurrently (default 4).
	MaxWorkers int
	// MaxDiffRowsPerTable caps the stored row differences per table
	// (default 100000). Further differences are counted but not stored and
	// the table is flagged truncated. 0 = unlimited.
	MaxDiffRowsPerTable int
	// PreviewBytes caps each stored value preview (default 256 bytes).
	PreviewBytes int
	// QueryTimeout bounds every single chunk query; 0 = none.
	QueryTimeout time.Duration
	// Snapshot: "" / "none" — each chunk query is independent;
	// "consistent" — every read of a side runs in one repeatable-read
	// transaction.
	Snapshot string
	// Reverify re-reads every stored difference after the table scan and
	// drops the ones that vanished (transient drift on a live database).
	Reverify bool
	// Normalize holds the value canonicalization rules.
	Normalize NormalizeOptions
	// IgnoreColumns lists column-name globs excluded from comparison.
	IgnoreColumns []string
	// Filters maps table patterns to WHERE fragments applied to both sides.
	Filters map[string]string
	// Progress receives throttled progress events; may be nil. Table
	// workers run concurrently, so the callback must be safe for
	// concurrent use.
	Progress func(ProgressEvent)
	// Logger is the structured logger; a no-op logger is used when nil.
	Logger *zap.Logger
}

// ProgressEvent reports scan progress of one table.
type ProgressEvent struct {
	TableKey  string
	LeftRows  int64
	RightRows int64
	Diffs     int64
	Batches   int64
	Chunk     string // human-readable key range just closed
	Stage     string // scanning | reverify | done
}

// EndpointInfo is the password-free identity of one side in a report.
type EndpointInfo struct {
	Label  string `json:"label"`
	Type   string `json:"type"`
	Schema string `json:"schema"`
	Family string `json:"family"`
}

// Totals aggregates the table summaries of a run.
type Totals struct {
	Tables        int64 `json:"tables"`
	Equal         int64 `json:"equal"`
	Different     int64 `json:"different"`
	SchemaDiff    int64 `json:"schema_diff"`
	OnlyLeft      int64 `json:"only_left_tables"`
	OnlyRight     int64 `json:"only_right_tables"`
	NoKey         int64 `json:"no_key"`
	Failed        int64 `json:"failed"`
	Skipped       int64 `json:"skipped"`
	ComparedRows  int64 `json:"compared_rows"`
	Matched       int64 `json:"matched"`
	OnlyLeftRows  int64 `json:"only_left_rows"`
	OnlyRightRows int64 `json:"only_right_rows"`
	ModifiedRows  int64 `json:"modified_rows"`
}

// Report is the complete outcome of a comparison run.
type Report struct {
	Version     int            `json:"version"`
	GeneratedAt string         `json:"generated_at"`
	DurationMs  int64          `json:"duration_ms"`
	Status      string         `json:"status"` // EQUAL | DIFFERENT | PARTIAL | FAILED
	Left        EndpointInfo   `json:"left"`
	Right       EndpointInfo   `json:"right"`
	Totals      Totals         `json:"totals"`
	Tables      []TableSummary `json:"tables"`
	Warnings    []string       `json:"warnings,omitempty"`
}

// computeTotals derives the report totals from the table summaries.
func computeTotals(tables []TableSummary) Totals {
	var t Totals
	for i := range tables {
		s := &tables[i]
		t.Tables++
		switch s.Status {
		case StatusEqual:
			t.Equal++
		case StatusDifferent:
			t.Different++
		case StatusSchemaDiff:
			t.SchemaDiff++
		case StatusOnlyLeft:
			t.OnlyLeft++
		case StatusOnlyRight:
			t.OnlyRight++
		case StatusNoKey, StatusKeyMismatch:
			t.NoKey++
		case StatusFailed, StatusInterrupted:
			t.Failed++
		case StatusSkipped:
			t.Skipped++
		}
		t.ComparedRows += s.LeftRows + s.RightRows
		t.Matched += s.Matched
		t.OnlyLeftRows += s.OnlyLeft
		t.OnlyRightRows += s.OnlyRight
		t.ModifiedRows += s.Modified
	}
	return t
}
