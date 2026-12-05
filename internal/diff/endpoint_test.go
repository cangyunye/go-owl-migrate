package diff

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/cangyunye/go-owl-migrate/internal/dialect"
)

// renderEndpoint builds an endpoint for SQL rendering. Oracle endpoints get a
// sqlmock answer for the one-time 11g probe.
func renderEndpoint(t *testing.T, dbType, family, schema string, legacy bool) *Endpoint {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var d dialect.Dialect
	if family == "oracle" {
		q := mock.ExpectQuery("SELECT 1 FROM DUAL")
		if legacy {
			q.WillReturnError(errors.New("ORA-00933: SQL command not properly ended"))
		} else {
			q.WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
		}
	}
	if dbType == "duckdb" {
		d = dialect.Dialect{TypeMapper: testMapper{}, IdentifierQuoter: testQuoter{}}
	} else if d, err = ResolveDialect(dbType); err != nil {
		t.Fatal(err)
	}
	return newEndpoint(Left, dbType, family, schema, db, d, "")
}

func TestRangeQuery_Rendering(t *testing.T) {
	cases := []struct {
		name, dbType, family, schema string
		legacy                       bool
		cols, key                    []string
		filter                       string
		lower, upper                 []any
		limit                        int
		wantSQL                      string
		wantArgs                     []any
	}{
		{
			name: "mysql single key", dbType: "mysql", family: "mysql", schema: "s",
			cols: []string{"a", "b"}, key: []string{"a"}, lower: []any{int64(5)}, limit: 10,
			wantSQL: "SELECT `a`, `b` FROM `s`.`t` WHERE `a` > ? ORDER BY `a` LIMIT 10", wantArgs: []any{int64(5)},
		},
		{
			name: "mysql composite key uses row values", dbType: "mysql", family: "mysql", schema: "s",
			cols: []string{"a", "b", "v"}, key: []string{"a", "b"}, lower: []any{int64(5), int64(7)}, limit: 10,
			wantSQL: "SELECT `a`, `b`, `v` FROM `s`.`t` WHERE (`a`, `b`) > (?, ?) ORDER BY `a`, `b` LIMIT 10", wantArgs: []any{int64(5), int64(7)},
		},
		{
			name: "mysql closed range", dbType: "mysql", family: "mysql", schema: "s",
			cols: []string{"a", "b"}, key: []string{"a"}, lower: []any{int64(5)}, upper: []any{int64(9)}, limit: 10,
			wantSQL: "SELECT `a`, `b` FROM `s`.`t` WHERE `a` > ? AND `a` <= ? ORDER BY `a` LIMIT 10", wantArgs: []any{int64(5), int64(9)},
		},
		{
			name: "driven range and tail have no limit", dbType: "mysql", family: "mysql", schema: "s",
			cols: []string{"a", "b"}, key: []string{"a"}, lower: []any{int64(5)}, limit: 0,
			wantSQL: "SELECT `a`, `b` FROM `s`.`t` WHERE `a` > ? ORDER BY `a`", wantArgs: []any{int64(5)},
		},
		{
			name: "mysql user filter", dbType: "mysql", family: "mysql", schema: "s",
			cols: []string{"a", "b"}, key: []string{"a"}, filter: "status = 1", limit: 10,
			wantSQL: "SELECT `a`, `b` FROM `s`.`t` WHERE (status = 1) ORDER BY `a` LIMIT 10",
		},
		{
			name: "postgres composite key", dbType: "postgres", family: "postgres", schema: "s",
			cols: []string{"a", "b"}, key: []string{"a", "b"}, lower: []any{int64(5), int64(7)}, limit: 10,
			wantSQL: `SELECT "a", "b" FROM "s"."t" WHERE ("a", "b") > ($1, $2) ORDER BY "a", "b" LIMIT 10`, wantArgs: []any{int64(5), int64(7)},
		},
		{
			// Oracle has no row-value bind comparison: the predicate expands
			// to the lexicographic form that still starts an index range.
			name: "oracle 12c composite key expanded", dbType: "oracle", family: "oracle", schema: "scott",
			cols: []string{"A", "B"}, key: []string{"A", "B"}, lower: []any{int64(5), int64(7)}, limit: 10,
			wantSQL:  `SELECT "A", "B" FROM "SCOTT"."T" WHERE ("A" >= :1 AND (("A" > :2) OR ("A" = :3 AND "B" > :4))) ORDER BY "A", "B" FETCH FIRST 10 ROWS ONLY`,
			wantArgs: []any{int64(5), int64(5), int64(5), int64(7)},
		},
		{
			name: "oracle composite closed range", dbType: "oracle", family: "oracle", schema: "scott",
			cols: []string{"A", "B"}, key: []string{"A", "B"}, lower: []any{int64(5), int64(7)}, upper: []any{int64(9), int64(3)}, limit: 10,
			wantSQL:  `SELECT "A", "B" FROM "SCOTT"."T" WHERE ("A" >= :1 AND (("A" > :2) OR ("A" = :3 AND "B" > :4))) AND ("A" <= :5 AND (("A" < :6) OR ("A" = :7 AND "B" <= :8))) ORDER BY "A", "B" FETCH FIRST 10 ROWS ONLY`,
			wantArgs: []any{int64(5), int64(5), int64(5), int64(7), int64(9), int64(9), int64(9), int64(3)},
		},
		{
			name: "oracle 11g rownum wrapper", dbType: "oracle", family: "oracle", schema: "scott", legacy: true,
			cols: []string{"A", "B"}, key: []string{"A"}, lower: []any{int64(5)}, limit: 10,
			wantSQL: `SELECT "A", "B" FROM (SELECT "A", "B" FROM "SCOTT"."T" WHERE "A" > :1 ORDER BY "A") WHERE ROWNUM <= 10`, wantArgs: []any{int64(5)},
		},
		{
			name: "oracle 11g tail", dbType: "oracle", family: "oracle", schema: "scott", legacy: true,
			cols: []string{"A", "B"}, key: []string{"A"}, limit: 0,
			wantSQL: `SELECT "A", "B" FROM (SELECT "A", "B" FROM "SCOTT"."T" ORDER BY "A")`,
		},
		{
			name: "duckdb single key", dbType: "duckdb", family: "duckdb", schema: "main",
			cols: []string{"a", "b"}, key: []string{"a"}, lower: []any{"k"}, limit: 10,
			wantSQL: `SELECT "a", "b" FROM "main"."t" WHERE "a" > ? ORDER BY "a" LIMIT 10`, wantArgs: []any{"k"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ep := renderEndpoint(t, c.dbType, c.family, c.schema, c.legacy)
			table := "t"
			if c.family == "oracle" {
				table = "T" // Oracle table names come from the dictionary in stored (upper) case
			}
			ref, err := ep.newTableRef(c.schema, table, c.cols, c.key, c.filter)
			if err != nil {
				t.Fatal(err)
			}
			gotSQL, gotArgs := ep.rangeQuery(ref, c.lower, c.upper, c.limit)
			if gotSQL != c.wantSQL {
				t.Errorf("sql:\n got %s\nwant %s", gotSQL, c.wantSQL)
			}
			if len(gotArgs) == 0 && len(c.wantArgs) == 0 {
				return
			}
			if len(gotArgs) != len(c.wantArgs) {
				t.Errorf("args: got %v, want %v", gotArgs, c.wantArgs)
			}
			for i := range gotArgs {
				if i < len(c.wantArgs) && gotArgs[i] != c.wantArgs[i] {
					t.Errorf("args[%d]: got %v, want %v", i, gotArgs[i], c.wantArgs[i])
				}
			}
		})
	}
}

func TestLookupQuery(t *testing.T) {
	ep := renderEndpoint(t, "mysql", "mysql", "s", false)
	ref, _ := ep.newTableRef("s", "t", []string{"a", "b", "v"}, []string{"a", "b"}, "")
	q, args := ep.lookupQuery(ref, [][]any{{int64(1), int64(2)}, {int64(3), int64(4)}}, false)
	want := "SELECT `a`, `b`, `v` FROM `s`.`t` WHERE (`a` = ? AND `b` = ?) OR (`a` = ? AND `b` = ?)"
	if q != want || len(args) != 4 {
		t.Errorf("lookup = %s %v", q, args)
	}
	q, _ = ep.lookupQuery(ref, [][]any{{int64(1), int64(2)}}, true)
	if want := "SELECT `a`, `b`, `v` FROM `s`.`t` WHERE (`a` = ? AND `b` = ?) FOR UPDATE"; q != want {
		t.Errorf("locking lookup = %s", q)
	}

	ref, _ = ep.newTableRef("s", "t", []string{"a", "b"}, []string{"a", "b"}, "status = 1")
	q, _ = ep.lookupQuery(ref, [][]any{{int64(1), int64(2)}}, false)
	if want := "SELECT `a`, `b` FROM `s`.`t` WHERE ((`a` = ? AND `b` = ?)) AND (status = 1)"; q != want {
		t.Errorf("filtered lookup = %s", q)
	}
}

// The lexicographic expansion must mean exactly what the row-value form
// means, for both bounds. Verified against a real engine so the truth table
// comes from SQLite, not from a second implementation in the test.
func TestExpandedKeyPredicate_MatchesRowValueSemantics(t *testing.T) {
	tbl := mkTable("main", "t", []string{"a", "b"}, [2]string{"a", "INTEGER"}, [2]string{"b", "INTEGER"})
	db := openSQLite(t, "rows.db")
	createTable(t, db, tbl)
	var rows [][]any
	for a := 0; a < 3; a++ {
		for b := 0; b < 3; b++ {
			rows = append(rows, []any{a, b})
		}
	}
	insertRows(t, db, "t", []string{"a", "b"}, rows...)

	rowValue := sqliteEndpoint(db, Left)
	expanded := sqliteEndpoint(db, Left)
	expanded.ExpandedKey = true
	keys := []string{"a", "b"}
	count := func(ep *Endpoint, lower, upper []any) int {
		ref, err := ep.newTableRef("main", "t", keys, keys, "")
		if err != nil {
			t.Fatal(err)
		}
		q, args := ep.rangeQuery(ref, lower, upper, 0)
		rs, err := db.Query(q, args...)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		defer rs.Close()
		n := 0
		for rs.Next() {
			n++
		}
		return n
	}
	for a := -1; a < 4; a++ {
		for b := -1; b < 4; b++ {
			for _, bounds := range []struct{ lower, upper []any }{
				{[]any{a, b}, nil},
				{nil, []any{a, b}},
				{[]any{a, b}, []any{a + 1, b - 1}},
				{[]any{a, b}, []any{a, b}},
			} {
				x, y := count(rowValue, bounds.lower, bounds.upper), count(expanded, bounds.lower, bounds.upper)
				if x != y {
					t.Errorf("bounds %v..%v: row-value form matched %d rows, expanded form %d", bounds.lower, bounds.upper, x, y)
				}
			}
		}
	}
}

// The foreign-key catalog is read for the endpoint's schema only, with the
// family's placeholder, and its names come back lower-cased.
func TestFKEdges_ScopedToSchema(t *testing.T) {
	cols := []string{"cs", "ct", "ps", "pt"}
	for _, tc := range []struct{ dbType, family, where string }{
		{"mysql", "mysql", `AND TABLE_SCHEMA = \?`},
		{"oracle", "oracle", `AND c\.owner = UPPER\(:1\)`},
		{"postgres", "postgres", `AND cn\.nspname = \$1`},
	} {
		t.Run(tc.family, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			d, err := ResolveDialect(tc.dbType)
			if err != nil {
				t.Fatal(err)
			}
			ep := newEndpoint(Right, tc.dbType, tc.family, "App", db, d, "")
			mock.ExpectQuery(tc.where).WithArgs("App").
				WillReturnRows(sqlmock.NewRows(cols).AddRow("App", "Child", "App", "Parent"))
			edges := fkEdges(context.Background(), ep)
			if len(edges) != 1 || edges[0] != [2]string{"app.child", "app.parent"} {
				t.Errorf("fkEdges = %v, want [[app.child app.parent]]", edges)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// A temporal compare key on Oracle is bound as text behind an explicit
// conversion: go-ora would send a time parameter as TIMESTAMP WITH TIME ZONE
// and the server read it in the session time zone, shifting a keyset bound.
func TestTemporalKey_OracleBindsText(t *testing.T) {
	ep := renderEndpoint(t, "oracle", "oracle", "scott", false)
	ref, err := ep.newTableRef("scott", "T", []string{"K", "V"}, []string{"K"}, "")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC)

	// DATE and TIMESTAMP keys: a TIMESTAMP without zone, microsecond text.
	ref.keyBase = []dialect.LogicalBase{dialect.LBDatetime}
	q, args := ep.rangeQuery(ref, []any{day}, nil, 10)
	if want := `SELECT "K", "V" FROM "SCOTT"."T" WHERE "K" > TO_TIMESTAMP(:1, 'YYYY-MM-DD HH24:MI:SS.FF6') ORDER BY "K" FETCH FIRST 10 ROWS ONLY`; q != want {
		t.Errorf("range sql:\n got %s\nwant %s", q, want)
	}
	if len(args) != 1 || boundText(args[0]) != "2026-01-04 00:00:00.000000" {
		t.Errorf("range args = %v", args)
	}
	q, args = ep.lookupQuery(ref, [][]any{{day}}, true)
	if want := `SELECT "K", "V" FROM "SCOTT"."T" WHERE ("K" = TO_TIMESTAMP(:1, 'YYYY-MM-DD HH24:MI:SS.FF6')) FOR UPDATE`; q != want || len(args) != 1 {
		t.Errorf("lookup = %s %v", q, args)
	}
	// The write statement's key predicate is rendered the same way.
	if got := parameterized(ep, ref, OpUpdate, []int{1}); got != `UPDATE "SCOTT"."T" SET "V" = :1 WHERE "K" = TO_TIMESTAMP(:2, 'YYYY-MM-DD HH24:MI:SS.FF6')` {
		t.Errorf("update template = %s", got)
	}

	// A key with a zone keeps its offset.
	inst := time.Date(2026, 5, 6, 7, 8, 9, 654321000, time.FixedZone("+05:45", 5*3600+45*60))
	ref.keyBase = []dialect.LogicalBase{dialect.LBTimestampTZ}
	q, args = ep.rangeQuery(ref, []any{inst}, nil, 10)
	if want := `WHERE "K" > TO_TIMESTAMP_TZ(:1, 'YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM') ORDER BY`; !contains(q, want) {
		t.Errorf("range sql = %s", q)
	}
	if len(args) != 1 || boundText(args[0]) != "2026-05-06 07:08:09.654321 +05:45" {
		t.Errorf("range args = %v", args)
	}

	// Any other key, and any key elsewhere, is bound as it is.
	ref.keyBase = nil
	q, args = ep.rangeQuery(ref, []any{int64(7)}, nil, 10)
	if want := `WHERE "K" > :1 ORDER BY "K"`; !contains(q, want) || len(args) != 1 || args[0] != int64(7) {
		t.Errorf("number key: %s %v", q, args)
	}
	pg := renderEndpoint(t, "postgres", "postgres", "s", false)
	pgRef, _ := pg.newTableRef("s", "t", []string{"k", "v"}, []string{"k"}, "")
	pgRef.keyBase = []dialect.LogicalBase{dialect.LBTimestamp}
	_, args = pg.rangeQuery(pgRef, []any{day}, nil, 10)
	if len(args) != 1 || args[0] != day {
		t.Errorf("PostgreSQL keeps binding the time itself: %v", args)
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

// boundText is the text a bound temporal key carries.
func boundText(v any) string {
	if t, ok := v.(timeText); ok {
		return t.text
	}
	return fmt.Sprintf("%T %v", v, v)
}

// The schema a side is read from: the configured one, the database a MySQL
// DSN names, none for an embedded file — and an error naming the side that
// has neither.
func TestSchemaOf(t *testing.T) {
	got, err := SchemaOf("source", "mysql", "root:p@tcp(127.0.0.1:3306)/app", "")
	if err != nil || got != "app" {
		t.Errorf("mysql without a schema = %q, %v; want the DSN's database", got, err)
	}
	got, err = SchemaOf("source", "mysql", "root:p@tcp(127.0.0.1:3306)/app", "other")
	if err != nil || got != "other" {
		t.Errorf("a configured schema must win: %q, %v", got, err)
	}
	if _, err = SchemaOf("target", "postgres", "postgres://u:p@h:5432/app?sslmode=disable", ""); err == nil ||
		!strings.Contains(err.Error(), "target.schema") {
		t.Errorf("postgres without a schema: %v, want an error naming the side", err)
	}
	if got, err = SchemaOf("source", "sqlite3", "/tmp/x.db", ""); err != nil || got != "" {
		t.Errorf("sqlite3 = %q, %v; want no schema", got, err)
	}
}
