package diff

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/cangyunye/go-owl-migrate/internal/dialect"
	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
)

// ── test fixtures: two real SQLite databases ──

type testMapper struct{}

func (testMapper) Name() string { return "sqlite3" }

func (testMapper) ToLogicalType(rawType string, length, precision, scale int) dialect.LogicalType {
	switch strings.ToUpper(rawType) {
	case "INTEGER", "INT", "BIGINT":
		return dialect.LogicalType{Base: dialect.LBInt}
	case "DECIMAL", "NUMERIC":
		return dialect.LogicalType{Base: dialect.LBNumeric, Precision: precision, Scale: scale}
	case "REAL", "DOUBLE":
		return dialect.LogicalType{Base: dialect.LBDouble}
	case "BLOB":
		return dialect.LogicalType{Base: dialect.LBBLOB}
	case "CHAR":
		return dialect.LogicalType{Base: dialect.LBChar}
	case "DATETIME", "TIMESTAMP":
		return dialect.LogicalType{Base: dialect.LBDatetime}
	case "JSON":
		return dialect.LogicalType{Base: dialect.LBJSON}
	default:
		return dialect.LogicalType{Base: dialect.LBVarchar}
	}
}

func (testMapper) FromLogicalType(dialect.LogicalType) string { return "TEXT" }

type testQuoter struct{}

func (testQuoter) Quote(n string) string         { return `"` + n + `"` }
func (testQuoter) QuotePreserve(n string) string { return `"` + n + `"` }
func (testQuoter) Unquote(q string) string       { return strings.Trim(q, `"`) }

func openSQLite(t *testing.T, name string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), name)+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func sqliteEndpoint(db *sql.DB, side Side) *Endpoint {
	return newEndpoint(side, "sqlite3", "sqlite3", "", db, dialect.Dialect{TypeMapper: testMapper{}, IdentifierQuoter: testQuoter{}}, "")
}

// mkTable builds a table definition: columns as {name, type} pairs and the
// primary-key column names.
func mkTable(schema, name string, pk []string, cols ...[2]string) *md.TableDef {
	tbl := &md.TableDef{TableSchema: schema, TableName: name, TableType: "TABLE"}
	for i, c := range cols {
		nullable := "YES"
		for _, k := range pk {
			if k == c[0] {
				nullable = "NO"
			}
		}
		tbl.Columns = append(tbl.Columns, &md.ColumnDef{TableSchema: schema, TableName: name, ColumnName: c[0],
			DataType: c[1], OrdinalPosition: i + 1, Nullable: nullable})
	}
	for i, k := range pk {
		tbl.PrimaryKeys = append(tbl.PrimaryKeys, &md.PrimaryKeyDef{TableSchema: schema, TableName: name,
			ConstraintName: "PK_" + name, ColumnName: k, OrdinalPosition: i + 1})
	}
	return tbl
}

// createTable materializes a table definition in SQLite (column types are
// advisory; the PK gets a real UNIQUE constraint).
func createTable(t *testing.T, db *sql.DB, tbl *md.TableDef) {
	t.Helper()
	var defs []string
	for _, c := range tbl.Columns {
		defs = append(defs, fmt.Sprintf(`"%s" %s`, c.ColumnName, c.DataType))
	}
	if len(tbl.PrimaryKeys) > 0 {
		var keys []string
		for _, k := range tbl.PrimaryKeys {
			keys = append(keys, `"`+k.ColumnName+`"`)
		}
		defs = append(defs, "PRIMARY KEY ("+strings.Join(keys, ", ")+")")
	}
	if _, err := db.Exec(fmt.Sprintf(`CREATE TABLE "%s" (%s)`, tbl.TableName, strings.Join(defs, ", "))); err != nil {
		t.Fatal(err)
	}
}

func insertRows(t *testing.T, db *sql.DB, table string, cols []string, rows ...[]any) {
	t.Helper()
	ph := strings.TrimSuffix(strings.Repeat("?,", len(cols)), ",")
	q := fmt.Sprintf(`INSERT INTO "%s" (%s) VALUES (%s)`, table,
		strings.Join(cols, ", "), ph)
	for _, r := range rows {
		if _, err := db.Exec(q, r...); err != nil {
			t.Fatal(err)
		}
	}
}

func modelOf(tables ...*md.TableDef) *md.SchemaModel {
	sm := md.NewSchemaModel()
	for _, tbl := range tables {
		if err := sm.AddTable(tbl); err != nil {
			panic(err)
		}
	}
	return sm
}

type pair struct {
	l, r *md.TableDef
}

// runCompare plans and compares every table pair, returning the summaries
// (keyed by table key) and the store for row-level assertions.
func runCompare(t *testing.T, leftDB, rightDB *sql.DB, pairs []pair, mutate func(*Config)) ([]TableSummary, *Store) {
	t.Helper()
	return runCompareOpts(t, leftDB, rightDB, pairs, PlanOptions{}, mutate)
}

// runCompareOpts is runCompare with explicit plan options (ignored columns,
// key overrides).
func runCompareOpts(t *testing.T, leftDB, rightDB *sql.DB, pairs []pair, opts PlanOptions, mutate func(*Config)) ([]TableSummary, *Store) {
	t.Helper()
	var lts, rts []*md.TableDef
	for _, p := range pairs {
		lts, rts = append(lts, p.l), append(rts, p.r)
	}
	opts.Left, opts.Right = testMapper{}, testMapper{}
	plan, err := BuildPlan(modelOf(lts...), modelOf(rts...), nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{}
	if mutate != nil {
		mutate(&cfg)
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "diff.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	summaries, err := NewEngine(cfg, store).CompareAll(context.Background(),
		sqliteEndpoint(leftDB, Left), sqliteEndpoint(rightDB, Right), plan, false)
	if err != nil {
		t.Fatalf("compare: %v", err)
	}
	return summaries, store
}

func summaryOf(t *testing.T, summaries []TableSummary, key string) TableSummary {
	t.Helper()
	for _, s := range summaries {
		if s.TableKey == key {
			return s
		}
	}
	t.Fatalf("table %s missing from summaries", key)
	return TableSummary{}
}

func assertTable(t *testing.T, s TableSummary, status TableStatus, left, right, matched, onlyL, onlyR, modified int64) {
	t.Helper()
	if s.Status != status {
		t.Errorf("status = %s, want %s (error: %s)", s.Status, status, s.Error)
	}
	if s.LeftRows != left || s.RightRows != right || s.Matched != matched ||
		s.OnlyLeft != onlyL || s.OnlyRight != onlyR || s.Modified != modified {
		t.Errorf("counts = L%d R%d matched %d onlyL %d onlyR %d modified %d, want L%d R%d matched %d onlyL %d onlyR %d modified %d",
			s.LeftRows, s.RightRows, s.Matched, s.OnlyLeft, s.OnlyRight, s.Modified,
			left, right, matched, onlyL, onlyR, modified)
	}
}

func keysOf(t *testing.T, store *Store, table string, typ DiffType) []string {
	t.Helper()
	var out []string
	if err := store.EachRow(context.Background(), table, []DiffType{typ}, func(rd RowDiff) error {
		var m map[string]any
		if err := json.Unmarshal([]byte(rd.KeyJSON), &m); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, 0, len(m))
		for k, v := range m {
			parts = append(parts, fmt.Sprintf("%s=%v", k, v))
		}
		out = append(out, strings.Join(parts, ","))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// The motivating case: the right side is denser than the left. A window
// defined by "first key + LIMIT n" would truncate the batch, misreport its
// tail as missing and never look at the right rows in between.
func TestCompare_DenserRightSideDoesNotShiftWindows(t *testing.T) {
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"name", "TEXT"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	var lrows, rrows [][]any
	for i := 1; i <= 20; i++ {
		rrows = append(rrows, []any{i, fmt.Sprintf("n%d", i)})
		if i%2 == 1 {
			lrows = append(lrows, []any{i, fmt.Sprintf("n%d", i)})
		}
	}
	insertRows(t, leftDB, "t", []string{"id", "name"}, lrows...)
	insertRows(t, rightDB, "t", []string{"id", "name"}, rrows...)

	for _, batch := range []int{1, 2, 3, 5, 7, 100} {
		summaries, store := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, func(c *Config) { c.BatchSize = batch })
		s := summaryOf(t, summaries, "main.t")
		assertTable(t, s, StatusDifferent, 10, 20, 10, 0, 10, 0)
		if got := keysOf(t, store, "main.t", OnlyRight); len(got) != 10 {
			t.Errorf("batch %d: stored %d ONLY_RIGHT rows, want 10", batch, len(got))
		}
	}
}

// Sparser right side plus differences at the head, in the middle and at the
// tail, on both sides of the key range of the driving table.
func TestCompare_HeadMiddleTailAndOutOfRangeRows(t *testing.T) {
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "TEXT"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	insertRows(t, leftDB, "t", []string{"id", "v"},
		[]any{10, "a"}, []any{11, "b"}, []any{12, "c"}, []any{13, "d"}, []any{14, "e"},
		[]any{15, "f"}, []any{16, "g"}, []any{17, "h"}, []any{18, "i"}, []any{19, "j"})
	insertRows(t, rightDB, "t", []string{"id", "v"},
		[]any{5, "before"},                      // before the left's first key
		[]any{10, "a"},                          // equal
		[]any{12, "C"},                          // modified
		[]any{13, "d"},                          // equal
		[]any{16, "g"},                          // equal
		[]any{17, "H"},                          // modified
		[]any{19, "j"},                          // equal
		[]any{20, "after"}, []any{25, "after2"}) // beyond the left's last key

	for _, batch := range []int{1, 3, 4, 50} {
		summaries, store := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, func(c *Config) { c.BatchSize = batch })
		s := summaryOf(t, summaries, "main.t")
		// left-only: 11, 14, 15, 18 · right-only: 5, 20, 25 · modified: 12, 17
		assertTable(t, s, StatusDifferent, 10, 9, 4, 4, 3, 2)
		if n := len(keysOf(t, store, "main.t", OnlyLeft)); n != 4 {
			t.Errorf("batch %d: ONLY_LEFT rows = %d, want 4", batch, n)
		}
		if n := len(keysOf(t, store, "main.t", OnlyRight)); n != 3 {
			t.Errorf("batch %d: ONLY_RIGHT rows = %d, want 3", batch, n)
		}
		rows, total, err := store.QueryRows(context.Background(), RowQuery{TableKey: "main.t", Types: []DiffType{Modified}})
		if err != nil || total != 2 {
			t.Fatalf("batch %d: modified rows = %d, %v", batch, total, err)
		}
		if rows[0].DiffCols[0] != "v" || rows[0].Left["v"] != "a" && rows[0].Left["v"] != "c" {
			t.Errorf("modified row preview: cols=%v left=%v", rows[0].DiffCols, rows[0].Left)
		}
		if rows[0].LeftHash == "" || rows[0].RightHash == "" || rows[0].LeftHash == rows[0].RightHash {
			t.Errorf("modified row must carry two distinct fingerprints: %q / %q", rows[0].LeftHash, rows[0].RightHash)
		}
	}
}

func TestCompare_EmptySides(t *testing.T) {
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	insertRows(t, rightDB, "t", []string{"id"}, []any{1}, []any{2}, []any{3})

	summaries, _ := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, func(c *Config) { c.BatchSize = 2 })
	assertTable(t, summaryOf(t, summaries, "main.t"), StatusDifferent, 0, 3, 0, 0, 3, 0)

	emptyDB := openSQLite(t, "empty.db")
	createTable(t, emptyDB, tbl)
	summaries, _ = runCompare(t, rightDB, emptyDB, []pair{{tbl, tbl}}, nil)
	assertTable(t, summaryOf(t, summaries, "main.t"), StatusDifferent, 3, 0, 0, 3, 0, 0)

	summaries, _ = runCompare(t, emptyDB, emptyDB, []pair{{tbl, tbl}}, nil)
	assertTable(t, summaryOf(t, summaries, "main.t"), StatusEqual, 0, 0, 0, 0, 0, 0)
}

// Composite key (id, sequence): the key space is ordered lexicographically
// and every row sits between its neighbours, whatever the batch size.
func TestCompare_CompositeKeyLexicographic(t *testing.T) {
	tbl := mkTable("main", "t", []string{"id", "sequence"}, [2]string{"id", "INTEGER"}, [2]string{"sequence", "INTEGER"}, [2]string{"v", "TEXT"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	var lrows, rrows [][]any
	for id := 1; id <= 6; id++ {
		for seq := 1; seq <= 5; seq++ {
			lv, rv := fmt.Sprintf("%d-%d", id, seq), fmt.Sprintf("%d-%d", id, seq)
			if id == 4 && seq == 4 {
				lv, rv = "changed", "original"
			}
			rrows = append(rrows, []any{id, seq, rv})
			if id == 3 && seq == 2 {
				continue // missing on the left
			}
			lrows = append(lrows, []any{id, seq, lv})
		}
	}
	insertRows(t, leftDB, "t", []string{"id", "sequence", "v"}, lrows...)
	insertRows(t, rightDB, "t", []string{"id", "sequence", "v"}, rrows...)

	for _, batch := range []int{1, 2, 4, 7, 30} {
		summaries, _ := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, func(c *Config) { c.BatchSize = batch })
		assertTable(t, summaryOf(t, summaries, "main.t"), StatusDifferent, 29, 30, 28, 0, 1, 1)
	}
}

// Text keys: pairing must not depend on Go's byte order agreeing with the
// database collation. "B" sorts before "a" in SQLite's BINARY collation but
// the join is by key equality inside a closed range, so nothing is missed.
func TestCompare_TextKeys(t *testing.T) {
	tbl := mkTable("main", "t", []string{"k"}, [2]string{"k", "TEXT"}, [2]string{"v", "INTEGER"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	insertRows(t, leftDB, "t", []string{"k", "v"}, []any{"B", 1}, []any{"b", 2}, []any{"é", 3}, []any{"", 4})
	insertRows(t, rightDB, "t", []string{"k", "v"}, []any{"A", 0}, []any{"B", 1}, []any{"a", 9}, []any{"b", 2}, []any{"zz", 7})

	summaries, _ := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, func(c *Config) { c.BatchSize = 1 })
	assertTable(t, summaryOf(t, summaries, "main.t"), StatusDifferent, 4, 5, 2, 2, 3, 0)
}

// A memory budget smaller than a batch cuts the page short; the loop must
// continue after the cut and still see every row.
func TestCompare_MemoryBudgetCutsBatch(t *testing.T) {
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"pad", "TEXT"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	var rows [][]any
	for i := 1; i <= 40; i++ {
		rows = append(rows, []any{i, strings.Repeat("x", 200)})
	}
	insertRows(t, leftDB, "t", []string{"id", "pad"}, rows...)
	insertRows(t, rightDB, "t", []string{"id", "pad"}, rows...)

	for _, budget := range []int64{1, 300, 2000} {
		summaries, _ := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, func(c *Config) {
			c.BatchSize = 20
			c.MaxBatchBytes = budget
		})
		assertTable(t, summaryOf(t, summaries, "main.t"), StatusEqual, 40, 40, 40, 0, 0, 0)
	}
}

func TestNormalize_Values(t *testing.T) {
	num := newColNorm(dialect.LogicalType{Base: dialect.LBNumeric}, false, NormalizeOptions{})
	intCol := newColNorm(dialect.LogicalType{Base: dialect.LBInt}, false, NormalizeOptions{})
	text := newColNorm(dialect.LogicalType{Base: dialect.LBVarchar}, false, NormalizeOptions{})
	char := newColNorm(dialect.LogicalType{Base: dialect.LBChar}, false, NormalizeOptions{TrimCharSpaces: true})
	floatCol := newColNorm(dialect.LogicalType{Base: dialect.LBDouble}, false, NormalizeOptions{})

	cases := []struct {
		name  string
		norm  colNorm
		a, b  any
		equal bool
	}{
		{"decimal 10.0 == 10.00 == 1e1", num, []byte("10.0"), "10.00", true},
		{"decimal 1e1 == int 10", num, []byte("1e1"), int64(10), true},
		{"decimal -0 == 0", num, []byte("-0.00"), []byte("0"), true},
		{"decimal 0.001 vs 0.0012", num, "0.001", "0.0012", false},
		{"int vs decimal text", intCol, int64(7), []byte("7.000"), true},
		{"oracle float64 NUMBER 10.5 vs text", num, 10.5, "10.50", true},
		{"null vs empty string", text, nil, "", false},
		{"empty strings equal", text, "", []byte(""), true},
		{"char trailing blanks trimmed", char, "abc  ", "abc", true},
		{"varchar trailing blanks kept", text, "abc ", "abc", false},
		{"bool vs tinyint", intCol, true, int64(1), true},
		{"float zero signs", floatCol, math.Copysign(0, -1), 0.0, true},
		{"bytes as text", text, []byte("héllo"), "héllo", true},
		{"big decimal precision kept", num, "123456789012345678901234567890.123456789", "123456789012345678901234567890.123456789", true},
		{"big decimal precision differs", num, "123456789012345678901234567890.123456789", "123456789012345678901234567890.123456780", false},
	}
	for _, c := range cases {
		x, y := c.norm.normalize(c.a), c.norm.normalize(c.b)
		if got := c.norm.equal(x, y); got != c.equal {
			t.Errorf("%s: equal(%v, %v) = %v, want %v (codes %q / %q)", c.name, c.a, c.b, got, c.equal, x.Code, y.Code)
		}
	}
}

func TestNormalize_Decimal(t *testing.T) {
	cases := map[string]string{
		"10.00": "10", "010": "10", "-0.0": "0", "0.100": "0.1", "1e3": "1000", "1.5e2": "150",
		"-2.50e-1": "-0.25", "1e-3": "0.001", ".5": "0.5", "5.": "5", "0001.20": "1.2",
	}
	for in, want := range cases {
		got, ok := normalizeDecimal(in)
		if !ok || got != want {
			t.Errorf("normalizeDecimal(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "abc", "1.2.3", "1e", "--1", " ", "0x10"} {
		if got, ok := normalizeDecimal(bad); ok {
			t.Errorf("normalizeDecimal(%q) accepted as %q", bad, got)
		}
	}
}

func TestNormalize_TimePrecisionAndZones(t *testing.T) {
	exact := newColNorm(dialect.LogicalType{Base: dialect.LBDatetime}, false, NormalizeOptions{})
	milli := newColNorm(dialect.LogicalType{Base: dialect.LBDatetime}, false, NormalizeOptions{TimePrecision: "millisecond"})
	tz := newColNorm(dialect.LogicalType{Base: dialect.LBTimestampTZ}, false, NormalizeOptions{})

	a := mustTime(t, "2024-01-02T03:04:05.123456Z")
	b := mustTime(t, "2024-01-02T03:04:05.123999Z")
	if exact.equal(exact.normalize(a), exact.normalize(b)) {
		t.Error("exact comparison must tell .123456 from .123999")
	}
	if !milli.equal(milli.normalize(a), milli.normalize(b)) {
		t.Error("millisecond alignment must treat .123456 and .123999 as equal")
	}
	// Same instant, different zone representations.
	c := mustTime(t, "2024-01-02T05:04:05.123456+02:00")
	if !tz.equal(tz.normalize(a), tz.normalize(c)) {
		t.Errorf("timestamptz must compare instants: %q vs %q", tz.normalize(a).Code, tz.normalize(c).Code)
	}
	// Wall-clock types keep the wall clock: DATETIME 05:04 in +02:00 is not 03:04 UTC.
	if exact.equal(exact.normalize(a), exact.normalize(c)) {
		t.Error("timestamp without time zone must compare wall clocks")
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
