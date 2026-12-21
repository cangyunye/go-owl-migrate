package exporter

import (
	"fmt"
	"reflect"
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
	// Oracle has no row-value comparison against binds, so the composite cursor
	// takes the expanded form and the key is bound once per occurrence — every
	// occurrence behind its own conversion.
	vals, toks = e.cursorBind(id, tbl, []string{"T", "N"}, []any{day, int64(7)})
	quoted, cols := []string{`"T"`, `"N"`}, []string{`"T"`, `"N"`}
	convAt := func(n int) string {
		return fmt.Sprintf("TO_TIMESTAMP(:%d, 'YYYY-MM-DD HH24:MI:SS.FF6')", n)
	}
	want := fmt.Sprintf(`("T" >= %s AND (("T" > %s) OR ("T" = %s AND "N" > :4)))`, convAt(1), convAt(2), convAt(3))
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

// Oracle and dameng reject a row-value comparison against binds — ("A","B") >
// (:1,:2) is ORA-01796 on Oracle, a syntax error on dameng — so from the
// second page on, every table with a composite key failed to export.
func TestKeysetPredicate_Composite(t *testing.T) {
	quoted := []string{`"A"`, `"B"`, `"C"`}
	conv := func(n int) string { return fmt.Sprintf("TO_TIMESTAMP_TZ(:%d, 'YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM')", n) }

	t.Run("oracle expands three keys in bind order", func(t *testing.T) {
		e := newTestExporter("oracle")
		toks := []string{":1", conv(2), ":3"}
		pred, bindToks, keyOf := e.keysetPredicate(quoted, toks, true)
		want := `("A" >= :1 AND (("A" > :2) OR ("A" = :3 AND "B" > ` + conv(4) + `) OR ("A" = :5 AND "B" = ` + conv(6) + ` AND "C" > :7)))`
		if pred != want {
			t.Errorf("predicate\n got: %s\nwant: %s", pred, want)
		}
		wantToks := []string{":1", ":2", ":3", conv(4), ":5", conv(6), ":7"}
		if !reflect.DeepEqual(bindToks, wantToks) || !reflect.DeepEqual(keyOf, []int{0, 0, 0, 1, 0, 1, 2}) {
			t.Errorf("binds = %v keys = %v", bindToks, keyOf)
		}
	})

	t.Run("single key stays a plain comparison", func(t *testing.T) {
		e := newTestExporter("oracle")
		pred, bindToks, keyOf := e.keysetPredicate([]string{`"A"`}, []string{":1"}, true)
		if pred != `"A" > :1` || !reflect.DeepEqual(bindToks, []string{":1"}) || !reflect.DeepEqual(keyOf, []int{0}) {
			t.Errorf("single key = %q %v %v", pred, bindToks, keyOf)
		}
	})

	t.Run("first page has no predicate and no binds", func(t *testing.T) {
		e := newTestExporter("oracle")
		pred, bindToks, keyOf := e.keysetPredicate(quoted, []string{":1", ":2", ":3"}, false)
		if pred != "" || bindToks != nil || keyOf != nil {
			t.Errorf("first page = %q %v %v", pred, bindToks, keyOf)
		}
	})

	t.Run("question marks are left in place", func(t *testing.T) {
		// OceanBase Oracle tenants over the MySQL wire.
		e := newTestExporter("oracle")
		e.cfg.PlaceholderFamily = "qmark"
		toks := []string{"?", "TO_TIMESTAMP(?, 'YYYY-MM-DD HH24:MI:SS.FF6')"}
		pred, bindToks, keyOf := e.keysetPredicate([]string{`"A"`, `"B"`}, toks, true)
		want := `("A" >= ? AND (("A" > ?) OR ("A" = ? AND "B" > TO_TIMESTAMP(?, 'YYYY-MM-DD HH24:MI:SS.FF6'))))`
		if pred != want || len(bindToks) != 4 || !reflect.DeepEqual(keyOf, []int{0, 0, 0, 1}) {
			t.Errorf("qmark predicate = %q %v %v", pred, bindToks, keyOf)
		}
	})

	t.Run("other families keep the row-value comparison", func(t *testing.T) {
		for _, dbType := range []string{"postgres", "mysql", "sqlite3"} {
			e := newTestExporter(dbType)
			ph := "$1"
			if dbType != "postgres" {
				ph = "?"
			}
			pred, bindToks, keyOf := e.keysetPredicate([]string{`"A"`, `"B"`}, []string{ph, ph}, true)
			want := fmt.Sprintf(`("A", "B") > (%s, %s)`, ph, ph)
			if pred != want || len(bindToks) != 2 || !reflect.DeepEqual(keyOf, []int{0, 1}) {
				t.Errorf("%s: %q %v %v", dbType, pred, bindToks, keyOf)
			}
		}
	})
}
