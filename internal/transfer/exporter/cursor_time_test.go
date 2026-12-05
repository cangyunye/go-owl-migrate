package exporter

import (
	"strings"
	"testing"
	"time"

	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
)

// A temporal keyset cursor on Oracle is bound as text behind an explicit
// conversion: bound as a time, go-ora sends a TIMESTAMP WITH TIME ZONE that
// the server reads in the session (client) time zone, and every page skipped
// the rows of the client's offset after its cursor — an export of a table
// keyed by a DATE with a time of day came back short (reproduced on Oracle
// 23ai in UTC+8: 280 of 300 rows at page size 50).
func TestCursorBind_OracleTemporalCursor(t *testing.T) {
	tbl := &md.TableDef{TableSchema: "SCOTT", TableName: "LOG", Columns: []*md.ColumnDef{
		{ColumnName: "T", DataType: "DATE"},
		{ColumnName: "Z", DataType: "TIMESTAMP(6) WITH TIME ZONE"},
		{ColumnName: "N", DataType: "NUMBER"},
	}}
	id := func(s string) string { return s }
	day := time.Date(2026, 1, 4, 5, 6, 7, 0, time.UTC)
	inst := time.Date(2026, 5, 6, 7, 8, 9, 654321000, time.FixedZone("+05:45", 5*3600+45*60))
	conv := "TO_TIMESTAMP(:1, 'YYYY-MM-DD HH24:MI:SS.FF6')"

	e := newTestExporter("oracle")
	vals, toks := e.cursorBind(id, tbl, []string{"T", "N"}, []any{day, int64(7)})
	if len(vals) != 2 || vals[0] != "2026-01-04 05:06:07.000000" || vals[1] != int64(7) {
		t.Errorf("oracle cursor values = %#v", vals)
	}
	if len(toks) != 2 || toks[0] != conv || toks[1] != ":2" {
		t.Errorf("oracle cursor comparisons = %v", toks)
	}
	// A key with a zone keeps its offset.
	vals, toks = e.cursorBind(id, tbl, []string{"Z"}, []any{inst})
	if len(vals) != 1 || vals[0] != "2026-05-06 07:08:09.654321 +05:45" ||
		toks[0] != "TO_TIMESTAMP_TZ(:1, 'YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM')" {
		t.Errorf("zoned cursor = %#v %v", vals, toks)
	}
	// Any other cursor is left alone.
	vals, toks = e.cursorBind(id, tbl, []string{"N"}, []any{int64(9)})
	if len(vals) != 1 || vals[0] != int64(9) || toks[0] != ":1" {
		t.Errorf("number cursor = %#v %v", vals, toks)
	}

	// The statement compares against the conversion, in both Oracle paginations.
	vals, toks = e.cursorBind(id, tbl, []string{"T", "N"}, []any{day, int64(7)})
	quoted, cols := []string{`"T"`, `"N"`}, []string{`"T"`, `"N"`}
	want := `("T", "N") > (` + conv + `, :2)`
	if got := e.batchQuery(tbl, cols, quoted, []string{"T", "N"}, toks, true, 0, ""); !strings.Contains(got, want) {
		t.Errorf("modern query lacks %s:\n%s", want, got)
	}
	legacy := newTestExporter("oracle")
	legacy.oracleLegacy = true
	if got := legacy.legacyQuery(`"T", "N"`, `"SCOTT"."LOG"`, nil, quoted, []string{"T", "N"}, toks, true, 0, ""); !strings.Contains(got, want) {
		t.Errorf("11g query lacks %s:\n%s", want, got)
	}

	// Elsewhere the time itself is bound.
	pg := newTestExporter("postgres")
	vals, toks = pg.cursorBind(id, tbl, []string{"T"}, []any{day})
	if len(vals) != 1 || vals[0] != day || toks[0] != "$1" {
		t.Errorf("postgres cursor = %#v %v", vals, toks)
	}
	my := newTestExporter("mysql")
	vals, toks = my.cursorBind(id, tbl, []string{"T"}, []any{day})
	if len(vals) != 1 || vals[0] != day || toks[0] != "?" {
		t.Errorf("mysql cursor = %#v %v", vals, toks)
	}
}
