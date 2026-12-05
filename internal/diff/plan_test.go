package diff

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
)

func planFor(t *testing.T, pairs []pair, opts PlanOptions) []TablePlan {
	t.Helper()
	var lts, rts []*md.TableDef
	for _, p := range pairs {
		if p.l != nil {
			lts = append(lts, p.l)
		}
		if p.r != nil {
			rts = append(rts, p.r)
		}
	}
	if opts.Left == nil {
		opts.Left, opts.Right = testMapper{}, testMapper{}
	}
	plan, err := BuildPlan(modelOf(lts...), modelOf(rts...), nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

// addUniqueIndex attaches an index to a table definition.
func addUniqueIndex(tbl *md.TableDef, name string, cols []string) {
	for i, c := range cols {
		tbl.AddIndex(&md.IndexDef{TableSchema: tbl.TableSchema, TableName: tbl.TableName, IndexName: name,
			IndexType: "BTREE", Uniqueness: "UNIQUE", ColumnName: c, OrdinalPosition: i + 1})
	}
}

// An interrupted table resumes after its last committed key range and ends
// with exactly the result of an uninterrupted run — whether the interruption
// hit the chunk loop or the tail sweep.
func TestCompare_ResumeFromCheckpoint(t *testing.T) {
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "TEXT"})
	build := func() (*sql.DB, *sql.DB) {
		leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
		createTable(t, leftDB, tbl)
		createTable(t, rightDB, tbl)
		for i := 1; i <= 60; i++ {
			lv, rv := "same", "same"
			if i == 33 {
				lv = "left33"
			}
			if i != 10 && i != 20 {
				insertRows(t, leftDB, "t", []string{"id", "v"}, []any{i, lv})
			}
			if i != 15 && i != 25 {
				insertRows(t, rightDB, "t", []string{"id", "v"}, []any{i, rv})
			}
		}
		for i := 61; i <= 70; i++ { // beyond the left's last key: only the tail sweep sees them
			insertRows(t, rightDB, "t", []string{"id", "v"}, []any{i, "tail"})
		}
		return leftDB, rightDB
	}
	type outcome struct {
		summaries []TableSummary
		keys      []string
	}
	run := func(leftDB, rightDB *sql.DB, interrupt func(run *tableRun) bool) outcome {
		plan := planFor(t, []pair{{tbl, tbl}}, PlanOptions{})
		store, err := OpenStore(filepath.Join(t.TempDir(), "diff.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		testAfterFlush = nil
		if interrupt != nil {
			testAfterFlush = func(run *tableRun) {
				if interrupt(run) {
					cancel()
				}
			}
		}
		t.Cleanup(func() { testAfterFlush = nil })
		_, err = NewEngine(Config{BatchSize: 4}, store).CompareAll(ctx,
			sqliteEndpoint(leftDB, Left), sqliteEndpoint(rightDB, Right), plan, false)
		if interrupt != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("first run: got %v, want context cancellation", err)
		}
		if interrupt != nil {
			rec, err := store.GetTable(context.Background(), "main.t")
			if err != nil || rec.Status != StatusInterrupted || rec.Cursor == "" {
				t.Fatalf("interrupted table must keep a checkpoint: %+v %v", rec, err)
			}
		}
		summaries, err := NewEngine(Config{BatchSize: 4}, store).CompareAll(context.Background(),
			sqliteEndpoint(leftDB, Left), sqliteEndpoint(rightDB, Right), plan, true)
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		return outcome{summaries, storedDiffKeys(t, store, "main.t")}
	}

	leftDB, rightDB := build()
	full := run(leftDB, rightDB, nil)
	assertTable(t, summaryOf(t, full.summaries, "main.t"), StatusDifferent, 58, 68, 55, 2, 12, 1)

	for name, hit := range map[string]func(run *tableRun) bool{
		"after the third chunk": func(run *tableRun) bool { return run.batches == 3 },
		"inside the tail sweep": func(run *tableRun) bool { return run.batches > 0 && len(run.cur) == 1 && run.cur[0] == int64(64) },
	} {
		leftDB, rightDB := build()
		got := run(leftDB, rightDB, hit)
		assertTable(t, summaryOf(t, got.summaries, "main.t"), StatusDifferent, 58, 68, 55, 2, 12, 1)
		if strings.Join(got.keys, "|") != strings.Join(full.keys, "|") {
			t.Errorf("%s: resumed run stored different rows than the full run:\n got %v\nwant %v", name, got.keys, full.keys)
		}
		if s := summaryOf(t, got.summaries, "main.t"); s.Status == StatusInterrupted {
			t.Errorf("%s: resumed table still interrupted", name)
		}
	}
}

func storedDiffKeys(t *testing.T, store *Store, table string) []string {
	t.Helper()
	var out []string
	if err := store.EachRow(context.Background(), table, nil, func(rd RowDiff) error {
		out = append(out, string(rd.DiffType)+":"+strings.ReplaceAll(rd.KeyJSON, " ", ""))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

// The storage cap lists only the first N differences but keeps counting.
func TestCompare_DiffCapTruncatesListingNotCounts(t *testing.T) {
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	for i := 1; i <= 9; i++ {
		insertRows(t, leftDB, "t", []string{"id"}, []any{i})
	}
	summaries, store := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, func(c *Config) { c.MaxDiffRowsPerTable = 4 })
	s := summaryOf(t, summaries, "main.t")
	assertTable(t, s, StatusDifferent, 9, 0, 0, 9, 0, 0)
	if !s.Truncated || s.DiffStored != 4 {
		t.Errorf("truncated = %v, stored = %d; want true, 4", s.Truncated, s.DiffStored)
	}
	if n := len(storedDiffKeys(t, store, "main.t")); n != 4 {
		t.Errorf("stored %d rows, want 4", n)
	}
	if len(s.Warnings) == 0 || !strings.Contains(s.Warnings[0], "capped") {
		t.Errorf("truncation must be explained in the warnings: %v", s.Warnings)
	}
}

func TestCompare_FilterAppliesToBothSides(t *testing.T) {
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "INTEGER"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	for i := 1; i <= 10; i++ {
		insertRows(t, leftDB, "t", []string{"id", "v"}, []any{i, 1})
		insertRows(t, rightDB, "t", []string{"id", "v"}, []any{i, 1})
	}
	exec := func(db *sql.DB, q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(leftDB, `UPDATE "t" SET "v" = 99 WHERE "id" = 2`) // differs, but outside the filter
	exec(rightDB, `UPDATE "t" SET "v" = 99 WHERE "id" = 7`)
	exec(rightDB, `INSERT INTO "t" ("id", "v") VALUES (11, 1)`)

	plan, err := BuildPlan(modelOf(tbl), modelOf(tbl), nil, PlanOptions{Left: testMapper{}, Right: testMapper{}})
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "diff.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	summaries, err := NewEngine(Config{BatchSize: 3, Filters: map[string]string{"main.t": "id >= 5"}}, store).CompareAll(
		context.Background(), sqliteEndpoint(leftDB, Left), sqliteEndpoint(rightDB, Right), plan, false)
	if err != nil {
		t.Fatal(err)
	}
	// Inside the filter only id 7 differs; id 2 and 11 are outside it.
	assertTable(t, summaryOf(t, summaries, "main.t"), StatusDifferent, 6, 7, 5, 0, 1, 1)
	keys := storedDiffKeys(t, store, "main.t")
	if len(keys) != 2 || !strings.Contains(keys[0]+keys[1], "7") {
		t.Errorf("only row 7 differs inside the filter, got %v", keys)
	}
}

// Re-verify re-reads each listed difference: the one fixed behind the scan's
// back disappears from the report.
func TestCompare_ReverifyDropsTransientDiffs(t *testing.T) {
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "TEXT"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	for i := 1; i <= 10; i++ {
		v := "same"
		if i == 4 {
			insertRows(t, leftDB, "t", []string{"id", "v"}, []any{i, "fixed-later"})
			insertRows(t, rightDB, "t", []string{"id", "v"}, []any{i, "stale"})
			continue
		}
		if i == 6 {
			insertRows(t, leftDB, "t", []string{"id", "v"}, []any{i, "a"})
			insertRows(t, rightDB, "t", []string{"id", "v"}, []any{i, "b"})
			continue
		}
		insertRows(t, leftDB, "t", []string{"id", "v"}, []any{i, v})
		insertRows(t, rightDB, "t", []string{"id", "v"}, []any{i, v})
	}
	plan := planFor(t, []pair{{tbl, tbl}}, PlanOptions{})
	store, err := OpenStore(filepath.Join(t.TempDir(), "diff.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	testAfterFlush = func(run *tableRun) {
		// Rows 1..4 have been compared by the second chunk: fix row 4 now.
		if run.batches == 2 {
			if _, err := rightDB.Exec(`UPDATE "t" SET "v" = 'fixed-later' WHERE "id" = 4`); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(func() { testAfterFlush = nil })
	summaries, err := NewEngine(Config{BatchSize: 2, Reverify: true}, store).CompareAll(
		context.Background(), sqliteEndpoint(leftDB, Left), sqliteEndpoint(rightDB, Right), plan, false)
	if err != nil {
		t.Fatal(err)
	}
	s := summaryOf(t, summaries, "main.t")
	assertTable(t, s, StatusDifferent, 10, 10, 9, 0, 0, 1)
	if s.DiffStored != 1 {
		t.Errorf("stored %d differences after re-verify, want 1", s.DiffStored)
	}
	keys := storedDiffKeys(t, store, "main.t")
	if len(keys) != 1 || !strings.Contains(keys[0], "6") {
		t.Errorf("remaining difference should be row 6, got %v", keys)
	}
}

func TestCompare_IgnoredColumns(t *testing.T) {
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "TEXT"}, [2]string{"updated_at", "TEXT"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	insertRows(t, leftDB, "t", []string{"id", "v", "updated_at"}, []any{1, "a", "2024-01-01"}, []any{2, "b", "2024-01-01"})
	insertRows(t, rightDB, "t", []string{"id", "v", "updated_at"}, []any{1, "a", "2025-12-31"}, []any{2, "B", "2025-12-31"})

	plan, err := BuildPlan(modelOf(tbl), modelOf(tbl), nil, PlanOptions{Left: testMapper{}, Right: testMapper{}, IgnoreColumns: []string{"*.updated_at"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan[0].Columns) != 2 {
		t.Fatalf("compared columns = %v, want id and v only", plan[0].Columns)
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "diff.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	summaries, err := NewEngine(Config{}, store).CompareAll(context.Background(),
		sqliteEndpoint(leftDB, Left), sqliteEndpoint(rightDB, Right), plan, false)
	if err != nil {
		t.Fatal(err)
	}
	assertTable(t, summaryOf(t, summaries, "main.t"), StatusDifferent, 2, 2, 1, 0, 0, 1)
}

// ── preflight structure comparison ──

func TestBuildPlan_TableAndKeyDecisions(t *testing.T) {
	orders := mkTable("app", "orders", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"amount", "INTEGER"})
	ordersRight := mkTable("app", "orders", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"amount", "INTEGER"}, [2]string{"note", "TEXT"})
	leftOnly := mkTable("app", "left_only", []string{"id"}, [2]string{"id", "INTEGER"})
	rightOnly := mkTable("app", "right_only", []string{"id"}, [2]string{"id", "INTEGER"})
	noKey := mkTable("app", "nokey", nil, [2]string{"a", "TEXT"}, [2]string{"b", "TEXT"})
	noKeyRight := mkTable("app", "nokey", nil, [2]string{"a", "TEXT"}, [2]string{"b", "TEXT"})
	pkDiff := mkTable("app", "pkdiff", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"code", "TEXT"})
	pkDiffRight := mkTable("app", "pkdiff", []string{"code"}, [2]string{"id", "INTEGER"}, [2]string{"code", "TEXT"})

	plan, err := BuildPlan(modelOf(orders, leftOnly, noKey, pkDiff), modelOf(ordersRight, rightOnly, noKeyRight, pkDiffRight),
		nil, PlanOptions{Left: testMapper{}, Right: testMapper{}})
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]*TablePlan{}
	for i := range plan {
		byKey[plan[i].TableKey] = &plan[i]
	}
	if p := byKey["app.orders"]; p.KeySource != "primary" || p.NoDataCompare || len(p.Columns) != 2 {
		t.Errorf("orders: key=%v source=%q noData=%v cols=%v", p.KeyColumns, p.KeySource, p.NoDataCompare, p.Columns)
	} else if !hasKind(p.Issues, IssueColumnOnlyRight) {
		t.Errorf("orders: extra right column must be reported, issues=%v", p.Issues)
	}
	if p := byKey["app.left_only"]; p.Status != StatusOnlyLeft || !p.NoDataCompare {
		t.Errorf("left_only: status=%s noData=%v", p.Status, p.NoDataCompare)
	}
	if p := byKey["app.right_only"]; p.Status != StatusOnlyRight || p.Left != nil || p.Right == nil {
		t.Errorf("right_only: status=%s left=%v right=%v", p.Status, p.Left, p.Right)
	}
	if p := byKey["app.nokey"]; p.Status != StatusNoKey || !p.NoDataCompare {
		t.Errorf("nokey: status=%s noData=%v issues=%v", p.Status, p.NoDataCompare, p.Issues)
	}
	// The primary keys differ, but both tables share the unique index on code.
	// pkdiff: the primary key is id on the left and code on the right.
	pkDiff.GetColumn("code").Nullable = "NO"
	addUniqueIndex(pkDiff, "UX_PKDIFF_CODE", []string{"code"})
	pkDiffRight.Indexes = nil
	plan2, err := BuildPlan(modelOf(pkDiff), modelOf(pkDiffRight), nil, PlanOptions{Left: testMapper{}, Right: testMapper{}})
	if err != nil {
		t.Fatal(err)
	}
	if p := plan2[0]; p.KeySource != "unique" || len(p.KeyColumns) != 1 || p.KeyColumns[0] != "code" {
		t.Errorf("pkdiff: key=%v source=%q issues=%v", p.KeyColumns, p.KeySource, p.Issues)
	}
}

// The include patterns select left tables by their own schema name; the
// right side — usually a differently named schema — follows by table name,
// so a pattern bound to the left schema neither drops the pairs nor hides
// the tables that exist on the right only.
func TestBuildPlan_IncludeSelectsLeftAndPairsRight(t *testing.T) {
	orders := mkTable("prod", "orders", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"amount", "INTEGER"})
	ordersRight := mkTable("staging", "orders", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"amount", "INTEGER"})
	leftOnly := mkTable("prod", "left_only", []string{"id"}, [2]string{"id", "INTEGER"})
	rightOnly := mkTable("staging", "right_only", []string{"id"}, [2]string{"id", "INTEGER"})
	leftModel, rightModel := modelOf(orders, leftOnly), modelOf(ordersRight, rightOnly)

	for _, c := range []struct {
		include []string
		want    []TableStatus
	}{
		// The plan follows the left table order: left_only, orders, then the right-only ones.
		{nil, []TableStatus{StatusOnlyLeft, StatusEqual, StatusOnlyRight}},
		{[]string{"prod.*"}, []TableStatus{StatusOnlyLeft, StatusEqual, StatusOnlyRight}},
		{[]string{"prod.orders"}, []TableStatus{StatusEqual}},
		{[]string{"*.orders", "*.*_only"}, []TableStatus{StatusOnlyLeft, StatusEqual, StatusOnlyRight}},
		{[]string{"right_only"}, []TableStatus{StatusOnlyRight}},
		{[]string{"nothing_here"}, []TableStatus{}},
	} {
		plan, err := BuildPlan(leftModel, rightModel, c.include, PlanOptions{Left: testMapper{}, Right: testMapper{}})
		if err != nil {
			t.Fatal(err)
		}
		got := []TableStatus{}
		for _, tp := range plan {
			// StatusEqual stands for "paired": the real status is decided by the compare.
			if tp.Left != nil && tp.Right != nil {
				tp.Status = StatusEqual
			}
			got = append(got, tp.Status)
		}
		if strings.Join(statuses(got), ",") != strings.Join(statuses(c.want), ",") {
			t.Errorf("include %v: tables %v, want %v", c.include, got, c.want)
		}
		for _, tp := range plan {
			if tp.Left != nil && tp.Right != nil && tp.Right.TableSchema != "staging" {
				t.Errorf("include %v: %s paired with the wrong schema %s", c.include, tp.TableKey, tp.Right.TableSchema)
			}
		}
	}
}

func statuses(in []TableStatus) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = string(s)
	}
	return out
}

func TestBuildPlan_RejectsUnusableKeys(t *testing.T) {
	// Nullable unique index: NULL keys would silently escape every range.
	a := mkTable("app", "t", nil, [2]string{"code", "TEXT"}, [2]string{"seq", "INTEGER"})
	b := mkTable("app", "t", nil, [2]string{"code", "TEXT"}, [2]string{"seq", "INTEGER"})
	for _, tbl := range []*md.TableDef{a, b} {
		tbl.GetColumn("code").Nullable = "YES"
		tbl.GetColumn("seq").Nullable = "NO"
		addUniqueIndex(tbl, "UX_T", []string{"code", "seq"})
	}
	plan, err := BuildPlan(modelOf(a), modelOf(b), nil, PlanOptions{Left: testMapper{}, Right: testMapper{}})
	if err != nil {
		t.Fatal(err)
	}
	if plan[0].Status != StatusNoKey || !hasKind(plan[0].Issues, IssueNoKey) {
		t.Errorf("nullable unique index must not be chosen: status=%s issues=%v", plan[0].Status, plan[0].Issues)
	}

	// A configured key with a nullable column is refused with the reason.
	plan, err = BuildPlan(modelOf(a), modelOf(b), nil, PlanOptions{Left: testMapper{}, Right: testMapper{}, Keys: map[string][]string{"app.t": {"code"}}})
	if err != nil {
		t.Fatal(err)
	}
	if plan[0].Status != StatusKeyMismatch || !hasKind(plan[0].Issues, IssueKeyNullable) {
		t.Errorf("nullable configured key: status=%s issues=%v", plan[0].Status, plan[0].Issues)
	}

	// Different collations on a text key: the two sides would order the key
	// space differently, so the range of a batch would not cover the same rows.
	c := mkTable("app", "t", []string{"k"}, [2]string{"k", "TEXT"})
	d := mkTable("app", "t", []string{"k"}, [2]string{"k", "TEXT"})
	c.GetColumn("k").Collation = "utf8mb4_general_ci"
	d.GetColumn("k").Collation = "utf8mb4_bin"
	plan, err = BuildPlan(modelOf(c), modelOf(d), nil, PlanOptions{Left: testMapper{}, Right: testMapper{}})
	if err != nil {
		t.Fatal(err)
	}
	if plan[0].Status != StatusKeyMismatch || !hasKind(plan[0].Issues, IssueCollation) {
		t.Errorf("collation mismatch: status=%s issues=%v", plan[0].Status, plan[0].Issues)
	}
}

func TestBuildPlan_KeylessTablesGetCounts(t *testing.T) {
	a := mkTable("app", "t", nil, [2]string{"v", "TEXT"})
	b := mkTable("app", "t", nil, [2]string{"v", "TEXT"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, a)
	createTable(t, rightDB, b)
	insertRows(t, leftDB, "t", []string{"v"}, []any{"x"}, []any{"y"})
	insertRows(t, rightDB, "t", []string{"v"}, []any{"x"})
	summaries, _ := runCompare(t, leftDB, rightDB, []pair{{a, b}}, nil)
	s := summaryOf(t, summaries, "app.t")
	if s.Status != StatusNoKey || s.LeftRows != 2 || s.RightRows != 1 {
		t.Errorf("keyless table: status=%s left=%d right=%d; want NO_KEY, 2, 1", s.Status, s.LeftRows, s.RightRows)
	}
}

func TestCompare_SchemaDiffWithoutDataDiff(t *testing.T) {
	a := mkTable("app", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "VARCHAR"}, [2]string{"extra", "TEXT"})
	b := mkTable("app", "t", []string{"id"}, [2]string{"id", "DECIMAL"}, [2]string{"v", "TEXT"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, a)
	createTable(t, rightDB, b)
	insertRows(t, leftDB, "t", []string{"id", "v", "extra"}, []any{1, "a", "x"})
	insertRows(t, rightDB, "t", []string{"id", "v"}, []any{1, "a"})
	summaries, _ := runCompare(t, leftDB, rightDB, []pair{{a, b}}, nil)
	s := summaryOf(t, summaries, "app.t")
	assertTable(t, s, StatusSchemaDiff, 1, 1, 1, 0, 0, 0)
	if !hasKind(s.SchemaIssues, IssueColumnType) || !hasKind(s.SchemaIssues, IssueColumnOnlyLeft) {
		t.Errorf("type and column differences must be listed: %v", s.SchemaIssues)
	}
}

func hasKind(issues []SchemaIssue, kind string) bool {
	for _, is := range issues {
		if is.Kind == kind {
			return true
		}
	}
	return false
}

// Many tables share one diff store across worker goroutines.
func TestCompare_ConcurrentTables(t *testing.T) {
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	var pairs []pair
	for n := 0; n < 12; n++ {
		name := "t" + string(rune('a'+n))
		tbl := mkTable("main", name, []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "TEXT"})
		createTable(t, leftDB, tbl)
		createTable(t, rightDB, tbl)
		for i := 1; i <= 20+n; i++ {
			insertRows(t, leftDB, name, []string{"id", "v"}, []any{i, "x"})
			if i != n+1 { // one missing right row per table
				insertRows(t, rightDB, name, []string{"id", "v"}, []any{i, "x"})
			}
		}
		pairs = append(pairs, pair{tbl, tbl})
	}
	var events atomic.Int64 // Progress is called concurrently by the table workers
	summaries, store := runCompare(t, leftDB, rightDB, pairs, func(c *Config) {
		c.MaxWorkers = 8
		c.BatchSize = 3
		c.Progress = func(ProgressEvent) { events.Add(1) }
	})
	if len(summaries) != 12 {
		t.Fatalf("summaries = %d, want 12", len(summaries))
	}
	for n, s := range summaries {
		assertTable(t, s, StatusDifferent, int64(20+n), int64(19+n), int64(19+n), 1, 0, 0)
	}
	tables, err := store.ListTables(context.Background())
	if err != nil || len(tables) != 12 {
		t.Fatalf("stored tables = %d, %v", len(tables), err)
	}
}

// Some databases report primary-key columns as nullable unless NOT NULL is
// written out (SQLite does). A primary key is NOT NULL by definition: the
// key stays usable and the fact is only reported.
func TestCompare_PrimaryKeyReportedNullableStaysUsable(t *testing.T) {
	tbl := mkTable("main", "t", []string{"id", "seq"}, [2]string{"id", "INTEGER"}, [2]string{"seq", "INTEGER"}, [2]string{"v", "TEXT"})
	tbl.GetColumn("id").Nullable = "YES"
	tbl.GetColumn("seq").Nullable = "YES" // what PRAGMA table_info reports
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	for id := 1; id <= 7; id++ {
		for seq := 1; seq <= 3; seq++ {
			v := "same"
			if id == 4 && seq == 2 {
				insertRows(t, leftDB, "t", []string{"id", "seq", "v"}, []any{id, seq, "left"})
				insertRows(t, rightDB, "t", []string{"id", "seq", "v"}, []any{id, seq, "right"})
				continue
			}
			if !(id == 2 && seq == 1 || id == 5 && seq == 3) { // both are left-only
				insertRows(t, rightDB, "t", []string{"id", "seq", "v"}, []any{id, seq, v})
			}
			if !(id == 6 && seq == 1) { // right-only
				insertRows(t, leftDB, "t", []string{"id", "seq", "v"}, []any{id, seq, v})
			}
		}
	}
	summaries, _ := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, func(c *Config) { c.BatchSize = 2 })
	s := summaryOf(t, summaries, "main.t")
	// 21 key combinations: 1 modified, 2 left-only, 1 right-only.
	assertTable(t, s, StatusDifferent, 20, 19, 17, 2, 1, 1)
	if s.KeySource != "primary" || !hasKind(s.SchemaIssues, IssueKeyNullable) {
		t.Errorf("key source = %q, issues = %v; want the primary key plus a nullable notice", s.KeySource, s.SchemaIssues)
	}
	for _, is := range s.SchemaIssues {
		if is.Kind == IssueKeyNullable && is.Severity != "info" {
			t.Errorf("a nullable-reported primary-key column must be informational, got %s", is.Severity)
		}
	}
}
