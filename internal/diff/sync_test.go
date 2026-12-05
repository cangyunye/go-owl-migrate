package diff

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// openSQLiteFK opens a database that enforces foreign keys on every
// connection (SQLite checks them only when the pragma is on).
func openSQLiteFK(t *testing.T, name string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), name)+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// idValues returns id → v of a table.
func idValues(t *testing.T, db *sql.DB, table string) map[int64]string {
	t.Helper()
	rows, err := db.Query(`SELECT "id", "v" FROM "` + table + `" ORDER BY "id"`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var v string
		if err := rows.Scan(&id, &v); err != nil {
			t.Fatal(err)
		}
		out[id] = v
	}
	return out
}

func syncStatusOf(t *testing.T, store *Store, table string, id int64) (SyncStatus, string) {
	t.Helper()
	rows, err := store.RowsByIDs(context.Background(), []int64{id})
	if err != nil || len(rows) != 1 {
		t.Fatalf("row %d: %v (%d rows)", id, err, len(rows))
	}
	return rows[0].SyncStatus, rows[0].SyncError
}

// rowIDByKey finds the stored difference of a key value.
func rowIDByKey(t *testing.T, store *Store, table string, id int64) int64 {
	t.Helper()
	var found int64 = -1
	err := store.EachRow(context.Background(), table, nil, func(rd RowDiff) error {
		if strings.Contains(rd.KeyJSON, `"id":`) {
			var m map[string]any
			_ = json.Unmarshal([]byte(rd.KeyJSON), &m)
			if n, ok := m["id"].(float64); ok && int64(n) == id {
				found = rd.ID
			}
		}
		return nil
	})
	if err != nil || found < 0 {
		t.Fatalf("no stored difference for id %d (%v)", id, err)
	}
	return found
}

// standardDiff builds the table every direction test starts from:
//
//	left : 1 same · 10, 11 left-only · 30 L30 · 31 L31
//	right: 1 same · 20, 21 right-only · 30 R30 · 31 R31
func standardDiff(t *testing.T) (leftDB, rightDB *sql.DB, store *Store) {
	t.Helper()
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "TEXT"})
	leftDB, rightDB = openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	insertRows(t, leftDB, "t", []string{"id", "v"},
		[]any{1, "same"}, []any{10, "L10"}, []any{11, "L11"}, []any{30, "L30"}, []any{31, "L31"})
	insertRows(t, rightDB, "t", []string{"id", "v"},
		[]any{1, "same"}, []any{20, "R20"}, []any{21, "R21"}, []any{30, "R30"}, []any{31, "R31"})
	summaries, store := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, nil)
	assertTable(t, summaryOf(t, summaries, "main.t"), StatusDifferent, 5, 5, 1, 2, 2, 2)
	return leftDB, rightDB, store
}

func syncReq(leftDB, rightDB *sql.DB, store *Store, dir Direction, cfg SyncConfig) *SyncRequest {
	return &SyncRequest{Store: store, Left: sqliteEndpoint(leftDB, Left), Right: sqliteEndpoint(rightDB, Right),
		Direction: dir, Selection: SyncSelection{All: true}, Config: cfg}
}

func assertRows(t *testing.T, db *sql.DB, table string, want map[int64]string) {
	t.Helper()
	got := idValues(t, db, table)
	if len(got) != len(want) {
		t.Errorf("%s rows = %v, want %v", table, got, want)
		return
	}
	for id, v := range want {
		if got[id] != v {
			t.Errorf("%s row %d = %q, want %q", table, id, got[id], v)
		}
	}
}

// isEqualAgain re-compares the two databases and checks the outcome.
func isEqualAgain(t *testing.T, leftDB, rightDB *sql.DB, want TableStatus) {
	t.Helper()
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "TEXT"})
	summaries, _ := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, nil)
	s := summaryOf(t, summaries, "main.t")
	if s.Status != want {
		t.Errorf("re-compare status = %s (%+v), want %s", s.Status, s, want)
	}
}

func readTrim(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSync_L2R_MakesRightEqualLeft(t *testing.T) {
	ctx := context.Background()
	leftDB, rightDB, store := standardDiff(t)

	// A dry run resolves the plan and changes nothing.
	dry := syncReq(leftDB, rightDB, store, L2R, SyncConfig{})
	dry.DryRun = true
	res, err := RunSync(ctx, dry)
	if err != nil {
		t.Fatal(err)
	}
	// The two deletes are resolved but refused: they count as skipped, not
	// as statements that will run.
	if !res.DryRun || res.Plan.Inserts != 2 || res.Plan.Updates != 2 || res.Plan.Deletes != 0 || res.Plan.SkippedDeletes != 2 {
		t.Errorf("dry run plan = %+v", res.Plan.SyncTotals)
	}
	assertRows(t, rightDB, "t", map[int64]string{1: "same", 20: "R20", 21: "R21", 30: "R30", 31: "R31"})

	// Deletes are refused unless allowed explicitly.
	cfg := SyncConfig{}
	req := syncReq(leftDB, rightDB, store, L2R, cfg)
	req.BackupDir = t.TempDir()
	res, err = RunSync(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied != (SyncTotals{Inserts: 2, Updates: 2}) || res.Plan.SkippedDeletes != 2 || res.Failed != 0 || res.Conflicts != 0 {
		t.Errorf("applied = %+v, plan = %+v, failed %d conflicts %d", res.Applied, res.Plan.SyncTotals, res.Failed, res.Conflicts)
	}
	assertRows(t, rightDB, "t", map[int64]string{1: "same", 10: "L10", 11: "L11", 20: "R20", 21: "R21", 30: "L30", 31: "L31"})
	if st, _ := syncStatusOf(t, store, "main.t", rowIDByKey(t, store, "main.t", 20)); st != SyncSkipped {
		t.Errorf("refused delete must be recorded as SKIPPED, got %s", st)
	}
	if st, _ := syncStatusOf(t, store, "main.t", rowIDByKey(t, store, "main.t", 30)); st != SyncSynced {
		t.Errorf("applied update must be recorded as SYNCED, got %s", st)
	}
	if len(res.RollbackFiles) != 1 {
		t.Fatalf("rollback files = %v, want one", res.RollbackFiles)
	}
	rollback := readTrim(t, res.RollbackFiles[0])
	if strings.Count(rollback, "DELETE FROM") != 2 || strings.Count(rollback, "UPDATE ") != 2 || !strings.Contains(rollback, "SET \"v\" = 'R30'") {
		t.Errorf("rollback script must undo the two inserts and restore the old values:\n%s", rollback)
	}

	// Only the two refused deletes are left; allowed, they finish the job.
	summaries, store2 := runCompare(t, leftDB, rightDB, []pair{
		{mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "TEXT"}), mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "TEXT"})},
	}, nil)
	assertTable(t, summaryOf(t, summaries, "main.t"), StatusDifferent, 5, 7, 5, 0, 2, 0)
	cfg.AllowDelete = true
	req = syncReq(leftDB, rightDB, store2, L2R, cfg)
	req.BackupDir = t.TempDir()
	res, err = RunSync(ctx, req)
	if err != nil || res.Applied.Deletes != 2 {
		t.Fatalf("allowed deletes: %v %+v", err, res.Applied)
	}
	assertRows(t, rightDB, "t", map[int64]string{1: "same", 10: "L10", 11: "L11", 30: "L30", 31: "L31"})
	if rollback := readTrim(t, res.RollbackFiles[0]); strings.Count(rollback, "INSERT INTO") != 2 {
		t.Errorf("rollback of deletes must re-insert the rows:\n%s", rollback)
	}
	isEqualAgain(t, leftDB, rightDB, StatusEqual)
}

func TestSync_R2L_MakesLeftEqualRight(t *testing.T) {
	ctx := context.Background()
	leftDB, rightDB, store := standardDiff(t)
	req := syncReq(leftDB, rightDB, store, R2L, SyncConfig{AllowDelete: true})
	req.BackupDir = t.TempDir()
	res, err := RunSync(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied != (SyncTotals{Inserts: 2, Updates: 2, Deletes: 2}) {
		t.Errorf("applied = %+v", res.Applied)
	}
	assertRows(t, leftDB, "t", map[int64]string{1: "same", 20: "R20", 21: "R21", 30: "R30", 31: "R31"})
	assertRows(t, rightDB, "t", map[int64]string{1: "same", 20: "R20", 21: "R21", 30: "R30", 31: "R31"})
	isEqualAgain(t, leftDB, rightDB, StatusEqual)
}

// Rows that moved on behind the compare's back are never overwritten.
func TestSync_RecheckRefusesStaleDifferences(t *testing.T) {
	ctx := context.Background()
	leftDB, rightDB, store := standardDiff(t)
	exec := func(db *sql.DB, q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(rightDB, `UPDATE "t" SET "v" = 'edited-after-compare' WHERE "id" = 30`)
	exec(leftDB, `DELETE FROM "t" WHERE "id" = 10`) // the source row is gone
	exec(rightDB, `INSERT INTO "t" ("id", "v") VALUES (11, 'someone-inserted')`)

	res, err := RunSync(ctx, syncReq(leftDB, rightDB, store, L2R, SyncConfig{}))
	if err != nil {
		t.Fatal(err)
	}
	assertRows(t, rightDB, "t", map[int64]string{1: "same", 11: "someone-inserted", 20: "R20", 21: "R21",
		30: "edited-after-compare", 31: "L31"})
	if res.Applied.Updates != 1 || res.Noops != 1 || res.Conflicts != 2 {
		t.Errorf("applied %+v noops %d conflicts %d", res.Applied, res.Noops, res.Conflicts)
	}
	if st, msg := syncStatusOf(t, store, "main.t", rowIDByKey(t, store, "main.t", 30)); st != SyncConflict || !strings.Contains(msg, "changed since the compare") {
		t.Errorf("changed target row: %s (%s)", st, msg)
	}
	if st, msg := syncStatusOf(t, store, "main.t", rowIDByKey(t, store, "main.t", 10)); st != SyncNoop || !strings.Contains(msg, "source row no longer exists") {
		t.Errorf("vanished source row: %s (%s)", st, msg)
	}
	if st, msg := syncStatusOf(t, store, "main.t", rowIDByKey(t, store, "main.t", 11)); st != SyncConflict || !strings.Contains(msg, "different row with this key") {
		t.Errorf("occupied key: %s (%s)", st, msg)
	}
	// An identical row that appeared meanwhile needs no action at all.
	exec(leftDB, `UPDATE "t" SET "v" = 'someone-inserted' WHERE "id" = 11`)
	exec(rightDB, `UPDATE "t" SET "v" = 'R30' WHERE "id" = 30`)
	exec(leftDB, `INSERT INTO "t" ("id", "v") VALUES (10, 'back')`)
	_ = store.ResetSync(ctx, []string{"main.t"})
	res, err = RunSync(ctx, syncReq(leftDB, rightDB, store, L2R, SyncConfig{}))
	if err != nil {
		t.Fatal(err)
	}
	if st, msg := syncStatusOf(t, store, "main.t", rowIDByKey(t, store, "main.t", 11)); st != SyncNoop || !strings.Contains(msg, "identical") {
		t.Errorf("already-identical insert: %s (%s)", st, msg)
	}
}

// Merge inserts what each side is missing and lets the newer row win value
// differences; ties are conflicts, nothing is ever deleted.
func TestSync_MergeNewerWins(t *testing.T) {
	ctx := context.Background()
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"ts", "TEXT"}, [2]string{"v", "TEXT"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	insertRows(t, leftDB, "t", []string{"id", "ts", "v"},
		[]any{1, "2024-01-02T00:00:00Z", "left-newer"}, []any{2, "2024-01-01T00:00:00Z", "left-older"},
		[]any{3, "2024-01-01T00:00:00Z", "tie-l"}, []any{5, "2024-01-01T00:00:00Z", "left-only"}, []any{6, "same", "same"})
	insertRows(t, rightDB, "t", []string{"id", "ts", "v"},
		[]any{1, "2024-01-01T00:00:00Z", "right-older"}, []any{2, "2024-01-03T00:00:00Z", "right-newer"},
		[]any{3, "2024-01-01T00:00:00Z", "tie-r"}, []any{4, "2024-01-01T00:00:00Z", "right-only"}, []any{6, "same", "same"})
	_, store := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, nil)

	req := syncReq(leftDB, rightDB, store, Merge, SyncConfig{})
	req.Conflict, req.NewerColumn = ConflictNewer, "ts"
	res, err := RunSync(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied != (SyncTotals{Inserts: 2, Updates: 2}) || res.Conflicts != 1 || res.Failed != 0 {
		t.Errorf("applied %+v conflicts %d failed %d", res.Applied, res.Conflicts, res.Failed)
	}
	want := map[int64]string{
		1: "left-newer", 2: "right-newer", 5: "left-only", 4: "right-only", 6: "same",
	}
	assertRows(t, leftDB, "t", extend(want, map[int64]string{3: "tie-l"}))
	assertRows(t, rightDB, "t", extend(want, map[int64]string{3: "tie-r"}))
	if st, _ := syncStatusOf(t, store, "main.t", rowIDByKey(t, store, "main.t", 3)); st != SyncConflict {
		t.Errorf("tie must be a conflict, got %s", st)
	}
}

func extend(base, extra map[int64]string) map[int64]string {
	out := map[int64]string{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// SQL script mode writes what would be executed (and its undo) instead of
// touching the database; the script, run by hand, produces the same result.
func TestSync_SQLScriptMode(t *testing.T) {
	ctx := context.Background()
	leftDB, rightDB, store := standardDiff(t)
	req := syncReq(leftDB, rightDB, store, L2R, SyncConfig{AllowDelete: true})
	req.SQLOut = t.TempDir()
	res, err := RunSync(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if !res.SQLOnly || res.Applied != (SyncTotals{}) || len(res.SQLFiles) != 1 || len(res.RollbackFiles) != 1 {
		t.Fatalf("script mode result: %+v sql=%v rollback=%v", res, res.SQLFiles, res.RollbackFiles)
	}
	assertRows(t, rightDB, "t", map[int64]string{1: "same", 20: "R20", 21: "R21", 30: "R30", 31: "R31"})

	script := readTrim(t, res.SQLFiles[0])
	for _, want := range []string{"BEGIN;", "COMMIT;", `INSERT INTO "t" ("id", "v") VALUES (10, 'L10')`, `UPDATE "t" SET "v" = 'L30' WHERE "id" = 30`, `DELETE FROM "t" WHERE "id" = 20`} {
		if !strings.Contains(script, want) {
			t.Errorf("script lacks %q:\n%s", want, script)
		}
	}
	// Run the script by hand: the outcome equals a direct sync.
	tx, err := rightDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(script, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "--") || line == "BEGIN;" || line == "COMMIT;" {
			continue
		}
		if _, err := tx.Exec(strings.TrimSuffix(line, ";")); err != nil {
			tx.Rollback()
			t.Fatalf("script line %q: %v", line, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertRows(t, rightDB, "t", map[int64]string{1: "same", 10: "L10", 11: "L11", 30: "L30", 31: "L31"})
	isEqualAgain(t, leftDB, rightDB, StatusEqual)
}

// A failing statement either stops the batch (everything in it stays
// pending) or is skipped while the rest of the batch is committed.
func TestSync_OnErrorPolicies(t *testing.T) {
	ctx := context.Background()
	build := func(t *testing.T) (*sql.DB, *sql.DB, *Store) {
		t.Helper()
		tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "TEXT"})
		leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
		createTable(t, leftDB, tbl)
		// The right table refuses exactly one of the three rows.
		if _, err := rightDB.Exec(`CREATE TABLE "t" ("id" INTEGER PRIMARY KEY, "v" TEXT, CHECK ("id" <> 11))`); err != nil {
			t.Fatal(err)
		}
		insertRows(t, leftDB, "t", []string{"id", "v"}, []any{10, "a"}, []any{11, "b"}, []any{12, "c"})
		_, store := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, nil)
		return leftDB, rightDB, store
	}

	// stop (default): the batch is one transaction, a failure rolls all of
	// it back and the untouched rows stay pending for a retry.
	leftDB, rightDB, store := build(t)
	res, err := RunSync(ctx, syncReq(leftDB, rightDB, store, L2R, SyncConfig{OnError: "stop"}))
	if err == nil || res.Failed != 1 || !strings.Contains(err.Error(), "11") {
		t.Fatalf("stop policy: err=%v failed=%d", err, res.Failed)
	}
	assertRows(t, rightDB, "t", map[int64]string{})
	if st, _ := syncStatusOf(t, store, "main.t", rowIDByKey(t, store, "main.t", 11)); st != SyncFailed {
		t.Errorf("failing row = %s, want FAILED", st)
	}
	if st, _ := syncStatusOf(t, store, "main.t", rowIDByKey(t, store, "main.t", 10)); st != SyncPending {
		t.Errorf("rolled-back row = %s, want PENDING", st)
	}

	// skip_row: the failing row is dropped, the rest of the batch commits.
	leftDB, rightDB, store = build(t)
	res, err = RunSync(ctx, syncReq(leftDB, rightDB, store, L2R, SyncConfig{OnError: "skip_row"}))
	if err != nil {
		t.Fatal(err)
	}
	assertRows(t, rightDB, "t", map[int64]string{10: "a", 12: "c"})
	if res.Failed != 1 || res.Applied.Inserts != 2 {
		t.Errorf("skip_row: applied %+v failed %d", res.Applied, res.Failed)
	}
}

// Inserts follow parent → child and deletes child → parent on the
// destination, following its foreign keys (table names here sort the child
// first on purpose).
func TestSync_ForeignKeyOrder(t *testing.T) {
	ctx := context.Background()
	parent := mkTable("main", "zz_parent", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "TEXT"})
	child := mkTable("main", "aa_child", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"pid", "INTEGER"}, [2]string{"v", "TEXT"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLiteFK(t, "right.db")
	createTable(t, leftDB, parent)
	createTable(t, leftDB, child)
	createTable(t, rightDB, parent)
	if _, err := rightDB.Exec(`CREATE TABLE "aa_child" ("id" INTEGER PRIMARY KEY, "pid" INTEGER NOT NULL REFERENCES "zz_parent"("id"), "v" TEXT)`); err != nil {
		t.Fatal(err)
	}
	insertRows(t, leftDB, "zz_parent", []string{"id", "v"}, []any{1, "p1"})
	insertRows(t, leftDB, "aa_child", []string{"id", "pid", "v"}, []any{10, 1, "c10"})
	insertRows(t, rightDB, "zz_parent", []string{"id", "v"}, []any{2, "p2"})
	insertRows(t, rightDB, "aa_child", []string{"id", "pid", "v"}, []any{20, 2, "c20"})
	_, store := runCompare(t, leftDB, rightDB, []pair{{child, child}, {parent, parent}}, nil)

	res, err := RunSync(ctx, syncReq(leftDB, rightDB, store, L2R, SyncConfig{AllowDelete: true}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied != (SyncTotals{Inserts: 2, Deletes: 2}) {
		t.Errorf("applied = %+v", res.Applied)
	}
	assertRows(t, rightDB, "zz_parent", map[int64]string{1: "p1"})
	assertRows(t, rightDB, "aa_child", map[int64]string{10: "c10"})
}

// The selection decides exactly what is applied: by difference type, by
// individual rows, and never "everything" by accident.
func TestSync_Selection(t *testing.T) {
	ctx := context.Background()
	leftDB, rightDB, store := standardDiff(t)
	base := syncReq(leftDB, rightDB, store, L2R, SyncConfig{AllowDelete: true})

	if _, err := RunSync(ctx, &SyncRequest{Store: store, Left: base.Left, Right: base.Right, Direction: L2R}); err == nil {
		t.Error("an empty selection must be refused")
	}

	// Only the value differences: nothing is inserted or deleted.
	byType := *base
	byType.Selection = SyncSelection{Tables: []TableScope{{Table: "main.t", Types: []DiffType{Modified}}}}
	res, err := RunSync(ctx, &byType)
	if err != nil || res.Applied != (SyncTotals{Updates: 2}) {
		t.Fatalf("type scope: %v %+v", err, res.Applied)
	}
	assertRows(t, rightDB, "t", map[int64]string{1: "same", 20: "R20", 21: "R21", 30: "L30", 31: "L31"})

	// One single row, with its own direction (r2l on a left-only row is a
	// delete of the left row).
	one := *base
	one.Selection = SyncSelection{Tables: []TableScope{{
		Table: "main.t", RowIDs: []int64{rowIDByKey(t, store, "main.t", 10)}, Direction: R2L,
	}}}
	res, err = RunSync(ctx, &one)
	if err != nil || res.Applied != (SyncTotals{Deletes: 1}) {
		t.Fatalf("row scope: %v %+v", err, res.Applied)
	}
	assertRows(t, leftDB, "t", map[int64]string{1: "same", 11: "L11", 30: "L30", 31: "L31"})
	assertRows(t, rightDB, "t", map[int64]string{1: "same", 20: "R20", 21: "R21", 30: "L30", 31: "L31"})

	// A scope naming a table without stored differences is simply empty.
	none := *base
	none.Selection = SyncSelection{Tables: []TableScope{{Table: "main.nope"}}}
	res, err = RunSync(ctx, &none)
	if err != nil || len(res.Tables) != 0 || res.Applied != (SyncTotals{}) {
		t.Fatalf("empty scope: %v %+v", err, res)
	}
}

// A selection with PendingOnly plans only what a previous sync left undone:
// SYNCED and NOOP rows drop out of the counts, while a refused delete (so the
// client can retry it with allow_delete) and a conflict stay in.
func TestSync_PendingOnly(t *testing.T) {
	ctx := context.Background()
	leftDB, rightDB, store := standardDiff(t)
	base := syncReq(leftDB, rightDB, store, L2R, SyncConfig{})

	// Inserts and updates go through; the two deletes are refused.
	res, err := RunSync(ctx, base)
	if err != nil || res.Applied != (SyncTotals{Inserts: 2, Updates: 2}) || res.Plan.SkippedDeletes != 2 {
		t.Fatalf("first sync: %v %+v", err, res)
	}

	// A plain re-apply counts the finished rows again, and applying them is
	// harmless: every row is already identical, none turns into a conflict.
	replay := *base
	if plan, _, err := PlanSync(ctx, &replay); err != nil || plan.Selected != 4 {
		t.Fatalf("plan without PendingOnly = %+v (%v)", plan.SyncTotals, err)
	}
	if res, err := RunSync(ctx, &replay); err != nil || res.Applied != (SyncTotals{}) || res.Noops != 4 || res.Conflicts != 0 {
		t.Fatalf("re-apply: %v %+v", err, res)
	}

	done := *base
	done.Selection = SyncSelection{All: true, PendingOnly: true}
	plan, _, err := PlanSync(ctx, &done)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Selected != 0 || plan.SkippedDeletes != 2 {
		t.Fatalf("PendingOnly plan = %+v, want only the two refused deletes", plan.SyncTotals)
	}

	// With deletes allowed the refused rows are applied; then nothing is left.
	done.Config.AllowDelete = true
	if plan, _, err = PlanSync(ctx, &done); err != nil || plan.Selected != 2 || plan.Deletes != 2 {
		t.Fatalf("PendingOnly plan with allow_delete = %+v (%v)", plan.SyncTotals, err)
	}
	if res, err = RunSync(ctx, &done); err != nil || res.Applied != (SyncTotals{Deletes: 2}) {
		t.Fatalf("second sync: %v %+v", err, res)
	}
	if plan, _, err = PlanSync(ctx, &done); err != nil || plan.Selected != 0 {
		t.Fatalf("plan after everything is applied = %+v (%v)", plan.SyncTotals, err)
	}
	isEqualAgain(t, leftDB, rightDB, StatusEqual)
}

// The planner maps every difference type to the statement each direction
// needs, and never deletes in merge mode.
// rowsOf returns id → (v, note) of the table of the carried-column test.
func rowsOf(t *testing.T, db *sql.DB) map[int64][2]string {
	t.Helper()
	rows, err := db.Query(`SELECT "id", "v", "note" FROM "t" ORDER BY "id"`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int64][2]string{}
	for rows.Next() {
		var id int64
		var v, note string
		if err := rows.Scan(&id, &v, &note); err != nil {
			t.Fatal(err)
		}
		out[id] = [2]string{v, note}
	}
	return out
}

// A column excluded from the compare (ignore_columns) is still copied by an
// INSERT and restored by a delete rollback; an UPDATE never writes it.
func TestSync_IgnoredColumnsAreCarried(t *testing.T) {
	ctx := context.Background()
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "TEXT"}, [2]string{"note", "TEXT"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	cols := []string{"id", "v", "note"}
	insertRows(t, leftDB, "t", cols, []any{1, "same", "L1"}, []any{10, "L10", "L10n"}, []any{30, "L30", "L30n"})
	insertRows(t, rightDB, "t", cols, []any{1, "same", "R1"}, []any{20, "R20", "R20n"}, []any{30, "R30", "R30n"})
	ignore := PlanOptions{IgnoreColumns: []string{"*.note"}}
	summaries, store := runCompareOpts(t, leftDB, rightDB, []pair{{tbl, tbl}}, ignore,
		func(c *Config) { c.IgnoreColumns = ignore.IgnoreColumns })
	// Row 1 differs on the ignored column only: it is not a difference.
	assertTable(t, summaryOf(t, summaries, "main.t"), StatusDifferent, 3, 3, 1, 1, 1, 1)

	req := syncReq(leftDB, rightDB, store, L2R, SyncConfig{AllowDelete: true})
	req.BackupDir = t.TempDir()
	res, err := RunSync(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied != (SyncTotals{Inserts: 1, Updates: 1, Deletes: 1}) || res.Failed != 0 || res.Conflicts != 0 {
		t.Fatalf("applied = %+v, failed %d conflicts %d", res.Applied, res.Failed, res.Conflicts)
	}
	want := map[int64][2]string{
		1:  {"same", "R1"},  // never a difference: the target keeps its own ignored value
		10: {"L10", "L10n"}, // inserted with the ignored column
		30: {"L30", "R30n"}, // updated on the compared column only
	}
	if got := rowsOf(t, rightDB); len(got) != len(want) {
		t.Errorf("right rows = %v, want %d rows", got, len(want))
	} else {
		for id, w := range want {
			if got[id] != w {
				t.Errorf("right row %d = %v, want %v", id, got[id], w)
			}
		}
	}
	rollback := readTrim(t, res.RollbackFiles[0])
	if !strings.Contains(rollback, `'R20n'`) {
		t.Errorf("the rollback of the delete must re-insert the ignored column:\n%s", rollback)
	}
	if strings.Contains(rollback, `SET "note"`) {
		t.Errorf("an UPDATE rollback must not write the ignored column:\n%s", rollback)
	}

	summaries, _ = runCompareOpts(t, leftDB, rightDB, []pair{{tbl, tbl}}, ignore,
		func(c *Config) { c.IgnoreColumns = ignore.IgnoreColumns })
	assertTable(t, summaryOf(t, summaries, "main.t"), StatusEqual, 3, 3, 3, 0, 0, 0)
}

func TestResolveAction(t *testing.T) {
	cases := []struct {
		rd          RowDiff
		dir         Direction
		conflict    string
		allowDelete bool
		wantOp      string
		wantDir     Direction
		wantRefused bool
	}{
		{RowDiff{DiffType: OnlyLeft}, L2R, "", false, OpInsert, L2R, false},
		{RowDiff{DiffType: OnlyRight}, L2R, "", false, OpDelete, L2R, true},
		{RowDiff{DiffType: OnlyRight}, L2R, "", true, OpDelete, L2R, false},
		{RowDiff{DiffType: Modified}, L2R, "", false, OpUpdate, L2R, false},
		{RowDiff{DiffType: OnlyLeft}, R2L, "", false, OpDelete, R2L, true},
		{RowDiff{DiffType: OnlyRight}, R2L, "", false, OpInsert, R2L, false},
		{RowDiff{DiffType: Modified}, R2L, "", false, OpUpdate, R2L, false},
		{RowDiff{DiffType: OnlyLeft}, Merge, "", false, OpInsert, L2R, false},
		{RowDiff{DiffType: OnlyRight}, Merge, "", false, OpInsert, R2L, false},
		{RowDiff{DiffType: Modified}, Merge, ConflictLeft, false, OpUpdate, L2R, false},
		{RowDiff{DiffType: Modified}, Merge, ConflictRight, false, OpUpdate, R2L, false},
		{RowDiff{DiffType: Modified}, Merge, ConflictNewer, false, OpUpdate, dirNewer, false},
	}
	for i, c := range cases {
		op, dir, refused := resolveAction(c.rd, c.dir, c.conflict, c.allowDelete)
		if op != c.wantOp || dir != c.wantDir || refused != c.wantRefused {
			t.Errorf("case %d: got %s %s refused=%v, want %s %s refused=%v", i, op, dir, refused, c.wantOp, c.wantDir, c.wantRefused)
		}
	}
}

func TestFKOrder(t *testing.T) {
	edges := [][2]string{{"a.b", "a.a"}, {"a.c", "a.b"}, {"a.x", "a.y"}, {"a.y", "a.x"}} // x/y form a cycle
	keys := []string{"A.C", "A.B", "A.A", "A.X", "A.Y"}
	got := fkOrder(edges, keys, false)
	want := []string{"A.A", "A.B", "A.C", "A.X", "A.Y"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("fkOrder = %v, want %v", got, want)
	}
	if reversed := fkOrder(edges, keys, true); strings.Join(reversed, "|") != "A.Y|A.X|A.C|A.B|A.A" {
		t.Errorf("fkOrder reversed = %v", reversed)
	}
	// A table no edge links to another selected one is left alone: without
	// any foreign-key information the plan order stands.
	got = fkOrder(nil, []string{"A.CHILD", "A.PARENT", "A.LONE"}, true)
	if strings.Join(got, "|") != "A.CHILD|A.PARENT|A.LONE" {
		t.Errorf("fkOrder without edges = %v", got)
	}
	// …while the linked ones are ordered: the child goes first on deletes.
	got = fkOrder([][2]string{{"a.child", "a.parent"}}, []string{"A.LONE", "A.PARENT", "A.CHILD"}, true)
	if strings.Join(got, "|") != "A.CHILD|A.PARENT|A.LONE" {
		t.Errorf("fkOrder with an unlinked table = %v", got)
	}
}

func TestSQLLiteral(t *testing.T) {
	ts := mustTime(t, "2024-01-02T03:04:05.5Z")
	cases := []struct {
		v      any
		family string
		want   string
	}{
		{nil, "mysql", "NULL"},
		{int64(-5), "mysql", "-5"},
		{1.5, "postgres", "1.5"},
		{true, "mysql", "TRUE"},
		{false, "oracle", "0"},
		{"it's", "mysql", "'it''s'"},
		{[]byte{0x00, 0xff}, "mysql", "X'00FF'"},
		{[]byte{0x00, 0xff}, "postgres", `'\x00FF'::bytea`},
		{[]byte{0xab}, "oracle", "HEXTORAW('AB')"},
		{ts, "postgres", "TIMESTAMP '2024-01-02 03:04:05.5'"},
		{ts, "sqlite3", "'2024-01-02 03:04:05.5'"},
		// MySQL reads a backslash as an escape; the line breaks are escaped
		// so that a statement stays on one line.
		{"a\\b", "mysql", `'a\\b'`},
		{"a\nb\x00", "mysql", `'a\nb\0'`},
		{"a\nb", "postgres", "'a\nb'"},
		// Oracle rejects a string literal over 4000 bytes.
		{strings.Repeat("é", 5000), "oracle", oracleLongLiteral(strings.Repeat("é", 5000))},
	}
	for _, c := range cases {
		if got := sqlLiteral(c.v, c.family); got != c.want {
			t.Errorf("sqlLiteral(%v, %s) = %s, want %s", c.v, c.family, got, c.want)
		}
	}
	// Every chunk of a long Oracle literal fits a literal, ends on a
	// character boundary, and the chunks spell the value again.
	long := strings.Repeat("x", 999) + "é" + strings.Repeat("y", 1500) + " it's"
	got := oracleLongLiteral(long)
	var back strings.Builder
	for _, part := range strings.Split(got, " || ") {
		if !strings.HasPrefix(part, "TO_CLOB('") || !strings.HasSuffix(part, "')") {
			t.Fatalf("chunk %q is not a TO_CLOB literal", part)
		}
		inner := strings.TrimSuffix(strings.TrimPrefix(part, "TO_CLOB('"), "')")
		if len(inner) > oracleLiteralChunk {
			t.Errorf("chunk of %d bytes", len(inner))
		}
		back.WriteString(strings.ReplaceAll(inner, "''", "'"))
	}
	if back.String() != long {
		t.Errorf("chunks spell %q, want the original value", back.String())
	}
}

// A rollback file is the exact reverse of what was applied, so it runs top
// to bottom under foreign keys, and it executes as it stands.
func TestSync_RollbackRunsInReverseOrder(t *testing.T) {
	ctx := context.Background()
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLiteFK(t, "right.db")
	for _, db := range []*sql.DB{leftDB, rightDB} {
		if _, err := db.Exec(`CREATE TABLE "nodes" ("id" INTEGER PRIMARY KEY, "pid" INTEGER REFERENCES "nodes"("id"), "v" TEXT)`); err != nil {
			t.Fatal(err)
		}
	}
	insertRows(t, leftDB, "nodes", []string{"id", "pid", "v"},
		[]any{1, nil, "p"}, []any{2, 1, "c1"}, []any{3, 2, "c2"})
	// The right-only row carries a value that spans lines, with a quote and
	// a semicolon in it: the undo has to read it back as one statement.
	insertRows(t, rightDB, "nodes", []string{"id", "pid", "v"}, []any{4, nil, "line1\nline2; it's"})
	tbl := mkTable("main", "nodes", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"pid", "INTEGER"}, [2]string{"v", "TEXT"})
	_, store := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, nil)

	req := syncReq(leftDB, rightDB, store, L2R, SyncConfig{AllowDelete: true})
	req.BackupDir = t.TempDir()
	res, err := RunSync(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied != (SyncTotals{Inserts: 3, Deletes: 1}) || len(res.RollbackFiles) != 1 || len(res.Warnings) != 0 {
		t.Fatalf("applied %+v, rollback files %v, warnings %v", res.Applied, res.RollbackFiles, res.Warnings)
	}
	rollback := readTrim(t, res.RollbackFiles[0])
	// Applied: DELETE 4, INSERT 1, 2, 3 (deletes go first). Reversed, the
	// children go before their parents, which the foreign keys require.
	want := []string{`DELETE FROM "nodes" WHERE "id" = 3;`, `DELETE FROM "nodes" WHERE "id" = 2;`,
		`DELETE FROM "nodes" WHERE "id" = 1;`, `INSERT INTO "nodes" ("id", "pid", "v") VALUES (4, NULL, 'line1`}
	at := -1
	for _, w := range want {
		if i := strings.Index(rollback[at+1:], w); i < 0 {
			t.Fatalf("rollback lacks %q after the previous statement:\n%s", w, rollback)
		} else {
			at += 1 + i
		}
	}
	if !strings.Contains(rollback, "-- Execute from top to bottom") || strings.Contains(rollback, "UNFINISHED") {
		t.Errorf("a finished run must have a top-to-bottom rollback file:\n%s", rollback)
	}
	if _, err := rightDB.Exec(rollback); err != nil {
		t.Fatalf("running the rollback file: %v\n%s", err, rollback)
	}
	// The right table is exactly as before the sync: the right-only row is
	// back with its multi-line value, the three inserted rows are gone.
	var id int64
	var v string
	if err := rightDB.QueryRow(`SELECT "id", "v" FROM "nodes"`).Scan(&id, &v); err != nil || id != 4 || v != "line1\nline2; it's" {
		t.Errorf("after the rollback the right table differs from its pre-sync state (id %d, %q, %v)", id, v, err)
	}
}

// A run that stops keeps its rollback file as written: application order,
// announced as such.
func TestSync_InterruptedRollbackKeepsApplicationOrder(t *testing.T) {
	ctx := context.Background()
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "TEXT"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	if _, err := rightDB.Exec(`CREATE TABLE "t" ("id" INTEGER PRIMARY KEY, "v" TEXT, CHECK ("id" <> 3))`); err != nil {
		t.Fatal(err)
	}
	insertRows(t, leftDB, "t", []string{"id", "v"}, []any{1, "a"}, []any{2, "b"}, []any{3, "c"})
	_, store := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, nil)

	req := syncReq(leftDB, rightDB, store, L2R, SyncConfig{BatchSize: 1})
	req.BackupDir = t.TempDir()
	res, err := RunSync(ctx, req)
	if err == nil || len(res.RollbackFiles) != 1 {
		t.Fatalf("the third statement must stop the run: err=%v files=%v", err, res.RollbackFiles)
	}
	rollback := readTrim(t, res.RollbackFiles[0])
	if !strings.Contains(rollback, "UNFINISHED RUN") || strings.Count(rollback, "DELETE FROM") != 2 {
		t.Errorf("the undo of the two committed rows must stay in application order:\n%s", rollback)
	}
	if i, j := strings.Index(rollback, `"id" = 1;`), strings.Index(rollback, `"id" = 2;`); i < 0 || j < 0 || i > j {
		t.Errorf("application order expected (1 before 2):\n%s", rollback)
	}
}

// A script carries the guards the request asked for; a run that changes
// nothing leaves no rollback file behind.
func TestSync_ScriptGuards(t *testing.T) {
	ctx := context.Background()
	leftDB, rightDB, store := standardDiff(t)
	req := syncReq(leftDB, rightDB, store, L2R, SyncConfig{DisableConstraints: true})
	req.SQLOut = t.TempDir()
	res, err := RunSync(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	script := readTrim(t, res.SQLFiles[0])
	// Deletes are refused here, so the script holds updates and inserts.
	if strings.Index(script, "PRAGMA foreign_keys = OFF;") > strings.Index(script, `UPDATE "t"`) ||
		strings.Index(script, "PRAGMA foreign_keys = ON;") < strings.LastIndex(script, "INSERT INTO") {
		t.Errorf("the guard must wrap the statements:\n%s", script)
	}
	if !strings.Contains(script, "-- main.t · UPDATE (l2r)") || !strings.Contains(script, "-- main.t · INSERT (l2r)") {
		t.Errorf("every (table, operation) block needs a heading:\n%s", script)
	}

	// The script changed nothing: applying the same differences for real
	// leaves a rollback file; applying them again changes nothing, and a
	// run without a single change leaves no file behind.
	assertRows(t, rightDB, "t", map[int64]string{1: "same", 20: "R20", 21: "R21", 30: "R30", 31: "R31"})
	req2 := syncReq(leftDB, rightDB, store, L2R, SyncConfig{})
	req2.BackupDir = t.TempDir()
	if res, err = RunSync(ctx, req2); err != nil || len(res.RollbackFiles) != 1 {
		t.Fatalf("real sync: err=%v files=%v", err, res.RollbackFiles)
	}
	first := res.RollbackFiles[0]
	req3 := syncReq(leftDB, rightDB, store, L2R, SyncConfig{})
	req3.BackupDir = req2.BackupDir
	if res, err = RunSync(ctx, req3); err != nil || res.Applied != (SyncTotals{}) || len(res.RollbackFiles) != 0 {
		t.Fatalf("nothing to change: err=%v applied=%+v files=%v", err, res.Applied, res.RollbackFiles)
	}
	if _, err := os.Stat(first); err != nil {
		t.Errorf("the first run's rollback file must survive the second run: %v", err)
	}
}

func TestTransactionWords(t *testing.T) {
	for family, want := range map[string][2]string{
		"oracle": {"", "COMMIT;"}, "mysql": {"START TRANSACTION;", "COMMIT;"}, "postgres": {"BEGIN;", "COMMIT;"}, "sqlite3": {"BEGIN;", "COMMIT;"},
	} {
		begin, commit := transactionWords(family)
		if begin != want[0] || commit != want[1] {
			t.Errorf("%s: %q %q, want %v", family, begin, commit, want)
		}
	}
}
