package diff

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	_ "modernc.org/sqlite" // diff.db is a plain SQLite file; no extra service needed
)

// ErrNotFound is returned when a table has no record in the store.
var ErrNotFound = errors.New("not found")

// Store persists the outcome of a comparison in a per-run SQLite database
// (diff.db). One connection plus a mutex keeps the concurrent table workers
// serialized on the write side without SQLITE_BUSY errors.
type Store struct {
	db   *sql.DB
	path string
	mu   sync.Mutex
}

// OpenStore creates (or opens) the diff database at path.
func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create diff db dir: %w", err)
	}
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open diff db: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: path}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("init diff db: %w", err)
	}
	return s, nil
}

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

// Close closes the underlying connection.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS diff_meta (
    k TEXT PRIMARY KEY,
    v TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS table_diffs (
    table_key         TEXT PRIMARY KEY,
    left_table        TEXT NOT NULL DEFAULT '',
    right_table       TEXT NOT NULL DEFAULT '',
    status            TEXT NOT NULL DEFAULT 'PENDING',
    key_columns       TEXT NOT NULL DEFAULT '[]',
    key_columns_right TEXT NOT NULL DEFAULT '[]',
    key_source        TEXT NOT NULL DEFAULT '',
    compared_columns  TEXT NOT NULL DEFAULT '[]',
    select_cols       TEXT NOT NULL DEFAULT '[]',
    left_rows         INTEGER NOT NULL DEFAULT 0,
    right_rows        INTEGER NOT NULL DEFAULT 0,
    matched           INTEGER NOT NULL DEFAULT 0,
    only_left         INTEGER NOT NULL DEFAULT 0,
    only_right        INTEGER NOT NULL DEFAULT 0,
    modified          INTEGER NOT NULL DEFAULT 0,
    diff_stored       INTEGER NOT NULL DEFAULT 0,
    truncated         INTEGER NOT NULL DEFAULT 0,
    schema_issues     TEXT NOT NULL DEFAULT '[]',
    warnings          TEXT NOT NULL DEFAULT '[]',
    duration_ms       INTEGER NOT NULL DEFAULT 0,
    error             TEXT NOT NULL DEFAULT '',
    cursor_json       TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS row_diffs (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    table_key       TEXT NOT NULL,
    diff_type       TEXT NOT NULL,
    key_json        TEXT NOT NULL,
    key_bind        TEXT NOT NULL DEFAULT '',
    diff_cols       TEXT NOT NULL DEFAULT '[]',
    left_json       TEXT NOT NULL DEFAULT '{}',
    right_json      TEXT NOT NULL DEFAULT '{}',
    left_hash       TEXT NOT NULL DEFAULT '',
    right_hash      TEXT NOT NULL DEFAULT '',
    sync_status     TEXT NOT NULL DEFAULT 'PENDING',
    sync_direction  TEXT NOT NULL DEFAULT '',
    sync_error      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_row_diffs_table ON row_diffs(table_key, diff_type, id);
CREATE INDEX IF NOT EXISTS idx_row_diffs_sync ON row_diffs(table_key, sync_status, id);
CREATE TABLE IF NOT EXISTS sync_log (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    created_at TEXT NOT NULL,
    table_key  TEXT NOT NULL,
    row_id     INTEGER NOT NULL,
    action     TEXT NOT NULL,
    direction  TEXT NOT NULL,
    detail     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_sync_log_row ON sync_log(row_id);
`)
	return err
}

func jsonText(v any) string {
	switch x := v.(type) {
	case nil:
		return "[]"
	case string:
		return x
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return "[]"
		}
		return string(b)
	}
}

func jsonStringList(s string) []string {
	var out []string
	_ = json.Unmarshal([]byte(s), &out)
	return out
}

// SetMeta stores key/value run metadata.
func (s *Store) SetMeta(ctx context.Context, kv map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for k, v := range kv {
		if _, err := tx.ExecContext(ctx, `INSERT INTO diff_meta(k, v) VALUES(?, ?)
ON CONFLICT(k) DO UPDATE SET v = excluded.v`, k, v); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// Meta returns the run metadata.
func (s *Store) Meta(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT k, v FROM diff_meta`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// PutTables inserts the planned tables as PENDING. A table that is compared
// again from scratch drops its previous row differences first (INSERT OR
// REPLACE would leave them orphaned under the new record).
func (s *Store) PutTables(ctx context.Context, tables []TableSummary) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for i := range tables {
		t := &tables[i]
		if _, err := tx.ExecContext(ctx, `DELETE FROM row_diffs WHERE table_key = ?`, t.TableKey); err != nil {
			tx.Rollback()
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM table_diffs WHERE table_key = ?`, t.TableKey); err != nil {
			tx.Rollback()
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO table_diffs
(table_key, left_table, right_table, status, key_columns, key_columns_right, key_source, compared_columns, select_cols,
 schema_issues, warnings, error, cursor_json)
VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '')`,
			t.TableKey, t.LeftTable, t.RightTable, t.Status,
			jsonText(orEmpty(t.KeyColumns)), jsonText(orEmpty(t.KeyColumnsRight)), t.KeySource,
			jsonText(orEmpty(t.ComparedColumns)), jsonText(orEmpty(t.Columns)),
			jsonText(orEmpty(t.SchemaIssues)), jsonText(orEmpty(t.Warnings)), t.Error)
		if err != nil {
			tx.Rollback()
			return fmt.Errorf("store table %s: %w", t.TableKey, err)
		}
	}
	return tx.Commit()
}

func orEmpty[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

// tableRecord is a stored table summary plus the resume cursor (the
// right-side key spelling travels in TableSummary.KeyColumnsRight).
type tableRecord struct {
	TableSummary
	Cursor string
}

const tableCols = `table_key, left_table, right_table, status, key_columns, key_columns_right, key_source, compared_columns, select_cols,
 left_rows, right_rows, matched, only_left, only_right, modified, diff_stored, truncated,
 schema_issues, warnings, duration_ms, error, cursor_json`

func scanTable(rows *sql.Rows) (*tableRecord, error) {
	var r tableRecord
	var keyCols, keyColsR, cmpCols, selCols, issues, warns string
	var truncated int
	if err := rows.Scan(&r.TableKey, &r.LeftTable, &r.RightTable, &r.Status, &keyCols, &keyColsR, &r.KeySource, &cmpCols, &selCols,
		&r.LeftRows, &r.RightRows, &r.Matched, &r.OnlyLeft, &r.OnlyRight, &r.Modified, &r.DiffStored, &truncated,
		&issues, &warns, &r.DurationMs, &r.Error, &r.Cursor); err != nil {
		return nil, err
	}
	r.KeyColumns = jsonStringList(keyCols)
	r.KeyColumnsRight = jsonStringList(keyColsR)
	r.ComparedColumns = jsonStringList(cmpCols)
	_ = json.Unmarshal([]byte(selCols), &r.Columns)
	_ = json.Unmarshal([]byte(issues), &r.SchemaIssues)
	_ = json.Unmarshal([]byte(warns), &r.Warnings)
	r.Truncated = truncated != 0
	return &r, nil
}

// GetTable loads one table record.
func (s *Store) GetTable(ctx context.Context, tableKey string) (*tableRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+tableCols+` FROM table_diffs WHERE table_key = ?`, tableKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, ErrNotFound
	}
	return scanTable(rows)
}

// ColumnsOf returns the compared select list of a stored table: the left and
// right spelling of every position and the role it played in the comparison.
func (s *Store) ColumnsOf(ctx context.Context, tableKey string) ([]StoredColumn, error) {
	rec, err := s.GetTable(ctx, tableKey)
	if err != nil {
		return nil, err
	}
	return rec.Columns, nil
}

// ListTables loads every table record ordered by table key.
func (s *Store) ListTables(ctx context.Context) ([]tableRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+tableCols+` FROM table_diffs ORDER BY table_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []tableRecord
	for rows.Next() {
		r, err := scanTable(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// TableStats are the counter deltas of one chunk.
type TableStats struct {
	LeftRows  int64
	RightRows int64
	Matched   int64
	OnlyLeft  int64
	OnlyRight int64
	Modified  int64
	Truncated bool
}

// CommitChunk atomically stores a chunk's row differences, advances the
// counters and records the resume cursor: an interrupted table always
// resumes exactly after the last fully processed key range.
func (s *Store) CommitChunk(ctx context.Context, tableKey string, rows []RowDiff, st TableStats, cursor string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for i := range rows {
		r := &rows[i]
		if _, err := tx.ExecContext(ctx, `INSERT INTO row_diffs
(table_key, diff_type, key_json, key_bind, diff_cols, left_json, right_json, left_hash, right_hash)
VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			tableKey, r.DiffType, r.KeyJSON, r.KeyBind, jsonText(orEmpty(r.DiffCols)),
			jsonText(orEmptyMap(r.Left)), jsonText(orEmptyMap(r.Right)), r.LeftHash, r.RightHash); err != nil {
			tx.Rollback()
			return err
		}
	}
	trunc := 0
	if st.Truncated {
		trunc = 1
	}
	if _, err := tx.ExecContext(ctx, `UPDATE table_diffs SET
	left_rows = left_rows + ?, right_rows = right_rows + ?, matched = matched + ?,
	only_left = only_left + ?, only_right = only_right + ?, modified = modified + ?,
	diff_stored = diff_stored + ?, truncated = MAX(truncated, ?), cursor_json = ?
WHERE table_key = ?`,
		st.LeftRows, st.RightRows, st.Matched, st.OnlyLeft, st.OnlyRight, st.Modified,
		len(rows), trunc, cursor, tableKey); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func orEmptyMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// UpdateTable persists the final (or interim) fields of a table.
func (s *Store) UpdateTable(ctx context.Context, t *TableSummary) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	trunc := 0
	if t.Truncated {
		trunc = 1
	}
	_, err := s.db.ExecContext(ctx, `UPDATE table_diffs SET status = ?, left_rows = ?, right_rows = ?, matched = ?,
	only_left = ?, only_right = ?, modified = ?, diff_stored = ?, truncated = ?, warnings = ?, duration_ms = ?, error = ?
WHERE table_key = ?`,
		t.Status, t.LeftRows, t.RightRows, t.Matched, t.OnlyLeft, t.OnlyRight, t.Modified,
		t.DiffStored, trunc, jsonText(orEmpty(t.Warnings)), t.DurationMs, t.Error, t.TableKey)
	return err
}

// RowQuery filters the stored row differences of one table.
type RowQuery struct {
	TableKey   string
	Types      []DiffType
	SyncStatus string
	Q          string // substring match on key / left / right previews
	Offset     int
	Limit      int
}

func (q RowQuery) where() (string, []any) {
	conds := []string{"table_key = ?"}
	args := []any{q.TableKey}
	if len(q.Types) > 0 {
		ors := make([]string, 0, len(q.Types))
		for _, t := range q.Types {
			ors = append(ors, "diff_type = ?")
			args = append(args, string(t))
		}
		conds = append(conds, "("+strings.Join(ors, " OR ")+")")
	}
	if q.SyncStatus != "" {
		conds = append(conds, "sync_status = ?")
		args = append(args, q.SyncStatus)
	}
	if q.Q != "" {
		like := "%" + strings.ToLower(q.Q) + "%"
		conds = append(conds, "(LOWER(key_json) LIKE ? OR LOWER(left_json) LIKE ? OR LOWER(right_json) LIKE ?)")
		args = append(args, like, like, like)
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

const rowCols = `id, table_key, diff_type, key_json, key_bind, diff_cols, left_json, right_json, left_hash, right_hash, sync_status, sync_direction, sync_error`

func scanRows(rows *sql.Rows) ([]RowDiff, error) {
	var out []RowDiff
	for rows.Next() {
		r, err := scanRowDiff(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// scanRowDiff reads one row_diffs record (columns in rowCols order).
func scanRowDiff(rows *sql.Rows) (RowDiff, error) {
	var r RowDiff
	var diffCols, left, right string
	if err := rows.Scan(&r.ID, &r.TableKey, &r.DiffType, &r.KeyJSON, &r.KeyBind, &diffCols, &left, &right,
		&r.LeftHash, &r.RightHash, &r.SyncStatus, &r.SyncDirection, &r.SyncError); err != nil {
		return r, err
	}
	r.DiffCols = jsonStringList(diffCols)
	_ = json.Unmarshal([]byte(left), &r.Left)
	_ = json.Unmarshal([]byte(right), &r.Right)
	return r, nil
}

// QueryRows returns one page of row differences and the total match count.
func (s *Store) QueryRows(ctx context.Context, q RowQuery) ([]RowDiff, int64, error) {
	where, args := q.where()
	var total int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM row_diffs`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+rowCols+` FROM row_diffs`+where+` ORDER BY id LIMIT ? OFFSET ?`,
		append(args, limit, q.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out, err := scanRows(rows)
	return out, total, err
}

// EachRow streams the row differences of a table in id order.
func (s *Store) EachRow(ctx context.Context, tableKey string, types []DiffType, fn func(RowDiff) error) error {
	q := RowQuery{TableKey: tableKey, Types: types}
	where, args := q.where()
	rows, err := s.db.QueryContext(ctx, `SELECT `+rowCols+` FROM row_diffs`+where+` ORDER BY id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanRowDiff(rows)
		if err != nil {
			return err
		}
		if err := fn(r); err != nil {
			return err
		}
	}
	return rows.Err()
}

// RowsByIDs loads specific row differences in id order.
func (s *Store) RowsByIDs(ctx context.Context, ids []int64) ([]RowDiff, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var out []RowDiff
	// chunk to keep the IN list small
	for start := 0; start < len(ids); start += 500 {
		end := min(start+500, len(ids))
		part := ids[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, `SELECT `+rowCols+` FROM row_diffs WHERE id IN (`+placeholders+`) ORDER BY id`, args...)
		if err != nil {
			return nil, err
		}
		got, err := scanRows(rows)
		rows.Close()
		if err != nil {
			return nil, err
		}
		out = append(out, got...)
	}
	return out, nil
}

// UpdateRow rewrites one stored difference after a re-verify.
func (s *Store) UpdateRow(ctx context.Context, r *RowDiff) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE row_diffs SET diff_type = ?, key_json = ?, key_bind = ?, diff_cols = ?, left_json = ?, right_json = ?,
	left_hash = ?, right_hash = ? WHERE id = ?`,
		r.DiffType, r.KeyJSON, r.KeyBind, jsonText(orEmpty(r.DiffCols)), jsonText(orEmptyMap(r.Left)), jsonText(orEmptyMap(r.Right)),
		r.LeftHash, r.RightHash, r.ID)
	return err
}

// DeleteRows removes row differences (re-verify found them resolved).
func (s *Store) DeleteRows(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for start := 0; start < len(ids); start += 500 {
		part := ids[start:min(start+500, len(ids))]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM row_diffs WHERE id IN (`+placeholders+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

// SetSync records the sync outcome of one row difference.
func (s *Store) SetSync(ctx context.Context, id int64, status SyncStatus, direction, errMsg, detail string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.ExecContext(ctx, `UPDATE row_diffs SET sync_status = ?, sync_direction = ?, sync_error = ? WHERE id = ?`,
		status, direction, errMsg, id); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO sync_log(created_at, table_key, row_id, action, direction, detail)
SELECT datetime('now'), table_key, id, ?, ?, ? FROM row_diffs WHERE id = ?`, status, direction, detail, id)
	return err
}

// SyncCounts summarizes the sync status of a table's stored differences.
func (s *Store) SyncCounts(ctx context.Context, tableKey string) (map[SyncStatus]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sync_status, COUNT(*) FROM row_diffs WHERE table_key = ? GROUP BY sync_status`, tableKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[SyncStatus]int64{}
	for rows.Next() {
		var st string
		var n int64
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[SyncStatus(st)] = n
	}
	return out, rows.Err()
}

// ResetSync marks every stored difference of the given tables pending again.
func (s *Store) ResetSync(ctx context.Context, tableKeys []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range tableKeys {
		if _, err := s.db.ExecContext(ctx, `UPDATE row_diffs SET sync_status = ?, sync_direction = '', sync_error = '' WHERE table_key = ?`,
			SyncPending, k); err != nil {
			return err
		}
	}
	return nil
}

// SyncLog is one audit entry of the sync stage.
type SyncLog struct {
	ID        int64  `json:"id"`
	CreatedAt string `json:"created_at"`
	TableKey  string `json:"table_key"`
	RowID     int64  `json:"row_id"`
	Action    string `json:"action"`
	Direction string `json:"direction"`
	Detail    string `json:"detail"`
}

// SyncHistory returns the newest sync log entries.
func (s *Store) SyncHistory(ctx context.Context, limit int) ([]SyncLog, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, created_at, table_key, row_id, action, direction, detail FROM sync_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncLog
	for rows.Next() {
		var l SyncLog
		if err := rows.Scan(&l.ID, &l.CreatedAt, &l.TableKey, &l.RowID, &l.Action, &l.Direction, &l.Detail); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
