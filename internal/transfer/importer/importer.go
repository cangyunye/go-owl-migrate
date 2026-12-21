package importer

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
	"go.uber.org/zap"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/simplifiedchinese"

	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
	"github.com/cangyunye/go-owl-migrate/internal/registry"
	"github.com/cangyunye/owljdbc"
)

// max64 returns the larger of a and b (guard against divide-by-zero in
// progress percentage math).
func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// Config holds importer configuration.
type Config struct {
	SourceDir                    string
	CSVDelimiter                 string
	CSVNullMarker                string
	NullIf                       []string
	NullIdentifiers              []string
	NullIdentifiersCaseSensitive bool
	NullIdentifierRegex          string
	OracleEmptyStringIsNull      bool
	NumericZeroNotNull           bool
	TruncateBefore               bool
	DisableConstraints           bool
	DisableTriggers              bool
	DropIndexes                  bool
	IndexDDL                     func(tbl *md.TableDef) (drop []string, recreate []string)
	CommitInterval               int
	ErrorPolicy                  string // skip_row/stop/log_only
	MaxErrors                    int
	// UseCopy enables the PostgreSQL COPY fast path for PG-family targets.
	UseCopy            bool
	MaxWorkers         int
	RespectForeignKeys bool
	DateTimeFormat     string
	// ColumnDatetimeFormats overrides DateTimeFormat per column
	// ("SCHEMA.TABLE.COLUMN", case-insensitive), same compact templates.
	ColumnDatetimeFormats    map[string]string // e.g. "yyyyMMddHHmmss"
	DateTimeFormatFallback   []string
	DateTimeTruncateToTarget bool
	TrimStrings              bool
	TargetDBType             string // "postgres", "mysql", "oracle" — affects quoting and placeholders
	// PlaceholderFamily overrides dialect-derived bind placeholders:
	// "qmark" (?), "colon" (:N) or "dollar" ($N). Used for OceanBase Oracle
	// tenants reached over the MySQL wire protocol.
	PlaceholderFamily  string
	SourceEncoding     string // ""=UTF-8, "GBK", "LATIN1" — CSV file encoding
	Logger             *zap.Logger
	NoQuoteIdentifiers bool
	// ProgressOut receives human-readable mid-table progress lines
	// ("  ↳ S.T: 120,000 / 450,000 rows…"), time-throttled. Defaults to
	// os.Stderr — it also lands in web job output, which captures stderr.
	ProgressOut io.Writer
	// ProgressInterval throttles the progress lines (default 5s).
	ProgressInterval time.Duration
}

// Importer reads CSV files and inserts data into a target database.
type Importer struct {
	db     *sql.DB
	cfg    Config
	logger *zap.Logger
	dec    *encoding.Decoder // source → UTF-8 (nil if no conversion needed)
	nullRe *regexp.Regexp
}

// New creates a new Importer.
func New(db *sql.DB, cfg Config) *Importer {
	if cfg.Logger == nil {
		cfg.Logger = zap.NewNop()
	}
	if cfg.ProgressOut == nil {
		cfg.ProgressOut = os.Stderr
	}
	if cfg.ProgressInterval <= 0 {
		cfg.ProgressInterval = 5 * time.Second
	}
	if cfg.CommitInterval == 0 {
		cfg.CommitInterval = 1000
	}
	if cfg.CSVDelimiter == "" {
		cfg.CSVDelimiter = ","
	}
	if cfg.CSVNullMarker == "" {
		cfg.CSVNullMarker = "\\N"
	}

	// Initialize encoding decoder if source encoding is specified and differs from UTF-8
	imp := &Importer{db: db, cfg: cfg, logger: cfg.Logger}
	if enc := getEncoding(cfg.SourceEncoding); enc != nil {
		imp.dec = enc.NewDecoder()
	}
	if cfg.NullIdentifierRegex != "" {
		if re, err := regexp.Compile(cfg.NullIdentifierRegex); err == nil {
			imp.nullRe = re
		} else {
			cfg.Logger.Warn("invalid null_identifiers regex; ignoring", zap.String("regex", cfg.NullIdentifierRegex), zap.Error(err))
		}
	}
	return imp
}

// getEncoding returns the encoding for a named charset, or nil for UTF-8/no-op.
func getEncoding(name string) encoding.Encoding {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "GBK", "GB2312", "GB18030":
		return simplifiedchinese.GBK
	case "LATIN1", "ISO-8859-1":
		return charmap.ISO8859_1
	case "LATIN9", "ISO-8859-15":
		return charmap.ISO8859_15
	case "WINDOWS-1252":
		return charmap.Windows1252
	case "SHIFT_JIS", "SJIS":
		return simplifiedchinese.GBK // approximate; shift-jis not common
	default:
		return nil
	}
}

// isMySQL returns true if the target database is MySQL or a MySQL-compatible dialect.
func (imp *Importer) isMySQL() bool {
	t := strings.ToLower(imp.cfg.TargetDBType)
	if f := owljdbc.ProfileFamily(t); f != "" {
		return f == "mysql"
	}
	// openGauss / PanWeiDB use PG wire protocol, not MySQL
	if t == "opengaussdb-mysql" || t == "panweidb-mysql" {
		return false
	}
	return t == "mysql" || t == "goldendb" || strings.HasSuffix(t, "-mysql")
}

// buildPlaceholders renders bind placeholders for n columns, honoring the
// optional PlaceholderFamily override.
func (imp *Importer) buildPlaceholders(n int) []string {
	p := make([]string, n)
	family := imp.cfg.PlaceholderFamily
	switch {
	case family == "qmark":
		for i := range p {
			p[i] = "?"
		}
	case family == "colon" || (family == "" && imp.isOracle()):
		for i := range p {
			p[i] = fmt.Sprintf(":%d", i+1)
		}
	case family == "dollar":
		for i := range p {
			p[i] = fmt.Sprintf("$%d", i+1)
		}
	case imp.isMySQL():
		for i := range p {
			p[i] = "?"
		}
	default:
		for i := range p {
			p[i] = fmt.Sprintf("$%d", i+1)
		}
	}
	return p
}

// isOracle returns true if the target database is Oracle or an Oracle-compatible dialect.
func (imp *Importer) isOracle() bool {
	t := strings.ToLower(imp.cfg.TargetDBType)
	if f := owljdbc.ProfileFamily(t); f != "" {
		return f == "oracle"
	}
	// openGauss / PanWeiDB use PG wire protocol ($N placeholders), not Oracle's :N
	if t == "opengaussdb-oracle" || t == "panweidb-oracle" {
		return false
	}
	// dm / timesten 只能经 agent 通道（JDBC ?），:N 由 sidecar BindRewriter 改写。
	return t == "oracle" || t == "dm" || t == "timesten" || strings.HasSuffix(t, "-oracle")
}

// maxBindParams is the bind-parameter ceiling of the MySQL and PostgreSQL wire
// protocols; multi-row batches must stay below it.
const maxBindParams = 65535

// useMultiRowInsert reports whether multi-row INSERT ... VALUES statements are
// usable for the target: the MySQL/PG wire protocols support them, including
// OceanBase Oracle tenants reached over the MySQL wire ("?" placeholders).
// Native Oracle (":N" binds) falls back to a reused prepared statement.
func (imp *Importer) useMultiRowInsert() bool {
	return imp.cfg.PlaceholderFamily == "qmark" || !imp.isOracle()
}

// useCopyFastPath reports whether the PostgreSQL COPY path is enabled and
// applicable to the target.
func (imp *Importer) useCopyFastPath() bool {
	return imp.cfg.UseCopy && !imp.isMySQL() && !imp.isOracle() && imp.cfg.PlaceholderFamily == ""
}

// importViaCopy loads all rows with a single COPY statement. It returns an
// error (leaving the table unchanged) when COPY fails, so the caller can fall
// back to the row-level engine.
func (imp *Importer) importViaCopy(ctx context.Context, conn dbConn, schema, table string, header []string, valsRows [][]any, rowIndexes []int, result *ImportResult) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin copy tx: %w", err)
	}
	stmt, err := tx.Prepare(pq.CopyInSchema(schema, table, header...))
	if err != nil {
		tx.Rollback()
		return fmt.Errorf("prepare copy: %w", err)
	}
	for i, vals := range valsRows {
		row := make([]any, len(vals))
		for j, v := range vals {
			// COPY text mode requires bytea as \x-hex, not raw bytes.
			if b, ok := v.([]byte); ok {
				row[j] = `\x` + hex.EncodeToString(b)
				continue
			}
			row[j] = v
		}
		if _, err := stmt.ExecContext(ctx, row...); err != nil {
			stmt.Close()
			tx.Rollback()
			return fmt.Errorf("copy row %d: %w", rowIndexes[i], err)
		}
	}
	if _, err := stmt.ExecContext(ctx); err != nil {
		stmt.Close()
		tx.Rollback()
		return fmt.Errorf("copy flush: %w", err)
	}
	if err := stmt.Close(); err != nil {
		tx.Rollback()
		return fmt.Errorf("close copy stmt: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit copy: %w", err)
	}
	result.Actual = int64(len(valsRows))
	return nil
}

// statementBatchRows sizes one multi-row INSERT statement: bounded by the
// commit interval and by the wire-protocol parameter limit.
func (imp *Importer) statementBatchRows(numCols int, multiRow bool) int {
	if !multiRow {
		return 1
	}
	n := imp.cfg.CommitInterval
	if n <= 0 {
		n = 1000
	}
	if numCols > 0 {
		if byArgs := maxBindParams / numCols; byArgs >= 1 && byArgs < n {
			n = byArgs
		}
	}
	if n < 1 {
		n = 1
	}
	return n
}

// buildMultiRowInsert renders INSERT INTO ... VALUES (...),(...),... for the
// given number of rows. Numbered placeholder families ($N, :N) continue their
// sequence across rows; the ? family simply repeats.
func (imp *Importer) buildMultiRowInsert(schema, table string, quotedCols []string, numRows, numCols int) string {
	numbered := imp.numberedPlaceholders()
	valueGroups := make([]string, numRows)
	n := 0
	for i := range valueGroups {
		ph := make([]string, numCols)
		for j := range ph {
			n++
			switch {
			case numbered == "dollar":
				ph[j] = fmt.Sprintf("$%d", n)
			case numbered == "colon":
				ph[j] = fmt.Sprintf(":%d", n)
			default:
				ph[j] = "?"
			}
		}
		valueGroups[i] = "(" + strings.Join(ph, ", ") + ")"
	}
	return fmt.Sprintf("INSERT INTO %s.%s (%s) VALUES %s",
		imp.quoteIdent(schema), imp.quoteIdent(table),
		strings.Join(quotedCols, ", "),
		strings.Join(valueGroups, ", "),
	)
}

// numberedPlaceholders reports the numbered placeholder style of the target:
// "dollar" for PG-family, "colon" for Oracle-family, "" for "?".
func (imp *Importer) numberedPlaceholders() string {
	switch imp.cfg.PlaceholderFamily {
	case "dollar":
		return "dollar"
	case "colon":
		return "colon"
	case "qmark":
		return ""
	}
	if imp.isOracle() {
		return "colon"
	}
	if imp.isMySQL() {
		return ""
	}
	return "dollar"
}

// salvageChunk re-inserts a failed batch one row at a time inside savepoints so
// only the genuinely bad rows are skipped. It returns the number of inserted
// rows and whether the caller must stop.
func (imp *Importer) salvageChunk(ctx context.Context, tx *sql.Tx, insertSQL string, chunk [][]any, rowIndexes []int, handleError func(int, error) bool) (int64, bool) {
	var ok int64
	for j, vals := range chunk {
		sp := fmt.Sprintf("owl_row_%d", j)
		tx.ExecContext(ctx, "SAVEPOINT "+sp)
		if _, err := tx.ExecContext(ctx, insertSQL, vals...); err != nil {
			tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+sp)
			if handleError(rowIndexes[j], err) {
				return ok, true
			}
			continue
		}
		tx.ExecContext(ctx, "RELEASE SAVEPOINT "+sp)
		ok++
	}
	return ok, false
}

// isDatetimeBindType reports whether values for this column type must be bound
// as time.Time instead of string (DATE / DATETIME / TIMESTAMP families).
func isDatetimeBindType(dataType string) bool {
	dt := strings.ToUpper(strings.TrimSpace(dataType))
	switch {
	case dt == "DATE" || dt == "DATETIME":
		return true
	case strings.HasPrefix(dt, "TIMESTAMP") || strings.HasPrefix(dt, "DATETIME"):
		return true
	}
	return false
}

// parseDatetimeBind parses the datetime string forms produced by the export
// pipeline into time.Time: the compact yyyyMMddHHmmss and the ISO-like
// spelling, each with optional sub-second digits and — for a column that
// stores a zone — a trailing offset the value keeps.
func parseDatetimeBind(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	layouts := []string{
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02T15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02",
		"20060102150405.999999999Z07:00",
		"20060102150405.999999999",
		"20060102150405",
		"20060102",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unparseable datetime %q", s)
}

// firstArgsAt 取诊断日志用:pos 行的前 3 个绑定值。
func firstArgsAt(valsRows [][]any, pos int) []any {
	if pos < 0 || pos >= len(valsRows) {
		return nil
	}
	row := valsRows[pos]
	if len(row) > 3 {
		return row[:3]
	}
	return row
}

// isPlaceholderLimitError detects wire-protocol parameter-limit failures so the
// batch can be bisected instead of falling back row by row.
func isPlaceholderLimitError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "too many placeholders") ||
		strings.Contains(msg, "parameters must be between") ||
		strings.Contains(msg, "exceeds the maximum number") ||
		strings.Contains(msg, "65535")
}

// maxErrorsReached reports whether the error ceiling has been hit.
func (imp *Importer) maxErrorsReached(result *ImportResult) bool {
	return imp.cfg.MaxErrors > 0 && result.Errors >= int64(imp.cfg.MaxErrors)
}

// convertRow maps one CSV record to typed SQL values, applying null semantics
// and data transforms.
func (imp *Importer) convertRow(tbl *md.TableDef, header []string, record []string) ([]any, error) {
	vals := make([]any, len(record))
	for j, v := range record {
		isNull := imp.isNullValue(v)
		if !isNull && imp.cfg.NumericZeroNotNull && j < len(header) && imp.isNumericColumn(tbl, header[j]) && isZeroNumeric(v) {
			isNull = true
		}
		if isNull {
			vals[j] = nil
			continue
		}
		val := imp.transformValueWithFormat(v, imp.datetimeFormatFor(tbl, header, j))
		if j < len(header) {
			if imp.cfg.DateTimeTruncateToTarget {
				if s, ok := val.(string); ok {
					val = truncateDatetimeToTarget(s, tbl.GetColumn(header[j]))
				}
			}
			// DATE/TIMESTAMP 目标列绑定 time.Time：部分驱动（达梦 JDBC 等）
			// 对字符串→日期不做隐式转换（类型转换异常），且 time.Time 经
			// owljdbc 帧协议携带 DATETIME 标记，微秒不丢失。
			if col := tbl.GetColumn(header[j]); col != nil && isDatetimeBindType(col.DataType) {
				if s, ok := val.(string); ok {
					if t, perr := parseDatetimeBind(s); perr == nil {
						val = t
					}
				}
			}
			if imp.needsNumericBoolean(tbl, header[j]) {
				val = numericBooleanValue(val)
			}
			if imp.isBinaryColumn(tbl, header[j]) {
				decoded, err := hex.DecodeString(v)
				if err != nil {
					return nil, fmt.Errorf("column %s: decode hex: %w", header[j], err)
				}
				val = decoded
			}
		}
		vals[j] = val
	}
	return vals, nil
}

// ImportResult holds the result of importing one table.
type ImportResult struct {
	Schema   string
	Table    string
	Expected int64
	Actual   int64
	Skipped  int64
	Errors   int64
	Duration time.Duration
	Err      error
}

// fkEdge describes a live foreign-key relationship in the target database:
// childSchema.childTable references parentSchema.parentTable.
type fkEdge struct {
	childSchema  string
	childTable   string
	parentSchema string
	parentTable  string
}

// targetFKEdges introspects live foreign keys from the target database.
// Best-effort: dialects without usable catalogs (e.g. duckdb/sqlite) return
// nil and callers fall back to unordered handling.
func (imp *Importer) targetFKEdges(ctx context.Context) []fkEdge {
	var q string
	switch {
	case imp.isMySQL():
		q = "SELECT TABLE_SCHEMA, TABLE_NAME, REFERENCED_TABLE_SCHEMA, REFERENCED_TABLE_NAME " +
			"FROM information_schema.KEY_COLUMN_USAGE " +
			"WHERE REFERENCED_TABLE_SCHEMA IS NOT NULL AND REFERENCED_TABLE_NAME IS NOT NULL"
	case imp.isOracle():
		q = "SELECT c.owner, c.table_name, r.owner, r.table_name " +
			"FROM all_constraints c " +
			"JOIN all_constraints r ON c.r_owner = r.owner AND c.r_constraint_name = r.constraint_name " +
			"WHERE c.constraint_type = 'R'"
	default:
		q = "SELECT cn.nspname, cc.relname, pn.nspname, pc.relname " +
			"FROM pg_constraint c " +
			"JOIN pg_class cc ON cc.oid = c.conrelid " +
			"JOIN pg_namespace cn ON cn.oid = cc.relnamespace " +
			"JOIN pg_class pc ON pc.oid = c.confrelid " +
			"JOIN pg_namespace pn ON pn.oid = pc.relnamespace " +
			"WHERE c.contype = 'f'"
	}

	rows, err := imp.db.QueryContext(ctx, q)
	if err != nil {
		imp.logger.Debug("target FK introspection unavailable, falling back to unordered handling", zap.Error(err))
		return nil
	}
	defer rows.Close()

	var edges []fkEdge
	for rows.Next() {
		var e fkEdge
		if err := rows.Scan(&e.childSchema, &e.childTable, &e.parentSchema, &e.parentTable); err != nil {
			imp.logger.Warn("scan FK edge", zap.Error(err))
			continue
		}
		edges = append(edges, e)
	}
	if err := rows.Err(); err != nil {
		imp.logger.Warn("iterate FK edges", zap.Error(err))
	}
	return edges
}

// topoOrder returns indexes sorted so that prerequisites precede dependents.
// deps lists {dependent, prerequisite} pairs; indexes caught in cycles are
// appended at the end in input order.
func topoOrder(n int, deps [][2]int) []int {
	inDegree := make([]int, n)
	prereqOf := make([][]int, n)
	for _, d := range deps {
		dependent, prereq := d[0], d[1]
		if dependent == prereq || dependent < 0 || dependent >= n || prereq < 0 || prereq >= n {
			continue
		}
		inDegree[dependent]++
		prereqOf[prereq] = append(prereqOf[prereq], dependent)
	}

	queue := make([]int, 0, n)
	for i := 0; i < n; i++ {
		if inDegree[i] == 0 {
			queue = append(queue, i)
		}
	}

	order := make([]int, 0, n)
	done := make([]bool, n)
	for len(queue) > 0 {
		i := queue[0]
		queue = queue[1:]
		order = append(order, i)
		done[i] = true
		for _, dependent := range prereqOf[i] {
			inDegree[dependent]--
			if inDegree[dependent] == 0 {
				queue = append(queue, dependent)
			}
		}
	}

	for i := 0; i < n; i++ {
		if !done[i] {
			order = append(order, i)
		}
	}
	return order
}

// metadataFKDeps derives {dependent, prerequisite} pairs from metadata
// foreign keys. Used as fallback when target-side introspection is empty.
func metadataFKDeps(tables []*md.TableDef) [][2]int {
	key := func(schema, table string) string {
		return strings.ToLower(schema) + "." + strings.ToLower(table)
	}
	index := make(map[string]int, len(tables))
	for i, t := range tables {
		index[key(t.TableSchema, t.TableName)] = i
	}

	var deps [][2]int
	for i, t := range tables {
		for _, fk := range t.ForeignKeys {
			if j, ok := index[key(fk.RefSchema, fk.RefTable)]; ok && j != i {
				deps = append(deps, [2]int{i, j})
			}
		}
	}
	return deps
}

// targetFKDeps maps live target-database foreign keys onto the batch being
// imported, returning {dependent, prerequisite} index pairs restricted to
// tables inside the batch.
func (imp *Importer) targetFKDeps(ctx context.Context, schemas, names []string) [][2]int {
	key := func(schema, table string) string {
		return strings.ToLower(schema) + "." + strings.ToLower(table)
	}
	index := make(map[string]int, len(schemas))
	for i := range schemas {
		index[key(schemas[i], names[i])] = i
	}

	var deps [][2]int
	seen := make(map[[2]int]bool)
	for _, e := range imp.targetFKEdges(ctx) {
		child, okChild := index[key(e.childSchema, e.childTable)]
		parent, okParent := index[key(e.parentSchema, e.parentTable)]
		if !okChild || !okParent || child == parent {
			continue
		}
		pair := [2]int{child, parent}
		if seen[pair] {
			continue
		}
		seen[pair] = true
		deps = append(deps, pair)
	}
	return deps
}

// truncateUnits empties all target tables before the parallel import starts.
//
// PostgreSQL family: a single multi-table TRUNCATE handles FKs within the
// batch (PG only accepts TRUNCATE of a referenced table when every referencing
// table is included in the same statement).
// MySQL/Oracle (and per-table fallback): TRUNCATE is blocked by the mere
// EXISTENCE of referencing FK constraints — row count and ordering do not
// matter. Such tables fall back to DELETE FROM, which empties only the batch
// tables and never touches tables outside the migration batch.
func (imp *Importer) truncateUnits(ctx context.Context, schemas, names []string) {
	quoted := make([]string, len(schemas))
	for i := range schemas {
		quoted[i] = imp.quoteIdent(schemas[i]) + "." + imp.quoteIdent(names[i])
	}

	if len(quoted) > 0 && !imp.isMySQL() && !imp.isOracle() {
		if _, err := imp.db.ExecContext(ctx, "TRUNCATE TABLE "+strings.Join(quoted, ", ")); err == nil {
			return
		} else {
			imp.logger.Warn("batch TRUNCATE failed (likely referenced by tables outside the migration batch), falling back to per-table handling",
				zap.Error(err))
		}
	}

	for _, full := range quoted {
		if _, err := imp.db.ExecContext(ctx, "TRUNCATE TABLE "+full); err != nil {
			imp.logger.Warn("TRUNCATE failed (FK constraint present or table missing), falling back to DELETE FROM",
				zap.String("table", full), zap.Error(err))
			if _, derr := imp.db.ExecContext(ctx, "DELETE FROM "+full); derr != nil {
				imp.logger.Warn("DELETE FROM failed (table may not exist)",
					zap.String("table", full), zap.Error(derr))
			}
		}
	}
}

// ImportTables imports CSV data for multiple tables.
func (imp *Importer) ImportTables(ctx context.Context, tables []*md.TableDef, schemaMapping map[string]string) ([]ImportResult, error) {
	type importUnit struct {
		tbl          *md.TableDef
		targetSchema string
	}
	units := make([]importUnit, len(tables))
	schemas := make([]string, len(tables))
	names := make([]string, len(tables))
	for i, t := range tables {
		targetSchema := t.TableSchema
		if m, ok := schemaMapping[targetSchema]; ok {
			targetSchema = m
		}
		units[i] = importUnit{tbl: t, targetSchema: targetSchema}
		schemas[i] = targetSchema
		names[i] = t.TableName
	}

	// Resolve live FK dependencies among the batch once: they drive both the
	// truncate order (children first) and, when respect_foreign_keys is set,
	// the insert order (parents first). Metadata FKs are fallback only.
	var deps [][2]int
	if imp.cfg.TruncateBefore || imp.cfg.RespectForeignKeys {
		deps = imp.targetFKDeps(ctx, schemas, names)
	}
	if imp.cfg.TruncateBefore {
		imp.truncateUnits(ctx, schemas, names)
	}
	if imp.cfg.RespectForeignKeys {
		if len(deps) == 0 {
			deps = metadataFKDeps(tables)
		}
		if len(deps) > 0 {
			reordered := make([]importUnit, 0, len(units))
			for _, i := range topoOrder(len(units), deps) {
				reordered = append(reordered, units[i])
			}
			units = reordered
		}
	}

	workers := imp.cfg.MaxWorkers
	if workers <= 0 {
		workers = 1
	}
	if imp.cfg.RespectForeignKeys && workers > 1 {
		imp.logger.Info("respect_foreign_keys: forcing sequential import to honor FK dependency order")
		workers = 1
	}
	if workers > len(units) {
		workers = len(units)
	}

	unitCh := make(chan importUnit, len(units))
	for _, u := range units {
		unitCh <- u
	}
	close(unitCh)

	var (
		results []ImportResult
		mu      sync.Mutex
		wg      sync.WaitGroup
	)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for u := range unitCh {
				select {
				case <-ctx.Done():
					return
				default:
				}

				result := imp.importOneTable(ctx, u.tbl, u.targetSchema)
				mu.Lock()
				results = append(results, result)
				mu.Unlock()
			}
		}()
	}

	wg.Wait()
	return results, nil
}

// dbConn abstracts operations available on both *sql.DB and *sql.Conn.
type dbConn interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

func (imp *Importer) guardStatements(ctx context.Context, conn dbConn, schema, table string) (disable []string, enable []string) {
	full := imp.quoteIdent(schema) + "." + imp.quoteIdent(table)
	switch {
	case imp.isMySQL():
		if imp.cfg.DisableConstraints {
			disable = append(disable, "SET FOREIGN_KEY_CHECKS=0")
			enable = append(enable, "SET FOREIGN_KEY_CHECKS=1")
		}
		if imp.cfg.DisableTriggers {
			imp.logger.Warn("disable_triggers is not supported on MySQL; skipping", zap.String("table", full))
		}
	case imp.isOracle():
		if imp.cfg.DisableTriggers {
			disable = append(disable, fmt.Sprintf("ALTER TABLE %s DISABLE ALL TRIGGERS", full))
			enable = append(enable, fmt.Sprintf("ALTER TABLE %s ENABLE ALL TRIGGERS", full))
		}
		if imp.cfg.DisableConstraints {
			for _, name := range imp.oracleFKConstraints(ctx, conn, schema, table) {
				quoted := imp.quoteIdent(name)
				disable = append(disable, fmt.Sprintf("ALTER TABLE %s DISABLE CONSTRAINT %s", full, quoted))
				enable = append(enable, fmt.Sprintf("ALTER TABLE %s ENABLE CONSTRAINT %s", full, quoted))
			}
		}
	default:
		if imp.cfg.DisableConstraints || imp.cfg.DisableTriggers {
			disable = append(disable, fmt.Sprintf("ALTER TABLE %s DISABLE TRIGGER ALL", full))
			enable = append(enable, fmt.Sprintf("ALTER TABLE %s ENABLE TRIGGER ALL", full))
		}
	}
	return disable, enable
}

func (imp *Importer) oracleFKConstraints(ctx context.Context, conn dbConn, schema, table string) []string {
	rows, err := conn.QueryContext(ctx,
		"SELECT constraint_name FROM all_constraints WHERE owner = UPPER(:1) AND table_name = UPPER(:2) AND constraint_type = 'R'",
		schema, table)
	if err != nil {
		imp.logger.Warn("query foreign key constraints failed", zap.Error(err))
		return nil
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			imp.logger.Warn("scan foreign key constraint row", zap.Error(err))
			continue
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		imp.logger.Warn("iterate foreign key constraints", zap.Error(err))
	}
	return names
}

func (imp *Importer) importOneTable(ctx context.Context, tbl *md.TableDef, targetSchema string) ImportResult {
	start := time.Now()
	key := fmt.Sprintf("%s.%s", tbl.TableSchema, tbl.TableName)
	result := ImportResult{Schema: targetSchema, Table: tbl.TableName}

	imp.logger.Info("Import started",
		zap.String("table", key),
		zap.String("target", fmt.Sprintf("%s.%s", targetSchema, tbl.TableName)),
	)

	var conn dbConn = imp.db
	if imp.isOracle() || (imp.isMySQL() && imp.cfg.DisableConstraints) {
		sqlConn, err := imp.db.Conn(ctx)
		if err != nil {
			result.Err = fmt.Errorf("acquire dedicated conn: %w", err)
			return result
		}
		defer sqlConn.Close()
		conn = sqlConn
	}

	if imp.isOracle() {
		if _, err := conn.ExecContext(ctx, "ALTER SESSION SET NLS_DATE_FORMAT = 'YYYY-MM-DD HH24:MI:SS'"); err != nil {
			imp.logger.Warn("Failed to set NLS_DATE_FORMAT", zap.Error(err))
		}
		if _, err := conn.ExecContext(ctx, "ALTER SESSION SET NLS_TIMESTAMP_FORMAT = 'YYYY-MM-DD HH24:MI:SS'"); err != nil {
			imp.logger.Warn("Failed to set NLS_TIMESTAMP_FORMAT", zap.Error(err))
		}
		if _, err := conn.ExecContext(ctx, "ALTER SESSION SET NLS_TIMESTAMP_TZ_FORMAT = 'YYYY-MM-DD HH24:MI:SS TZH:TZM'"); err != nil {
			imp.logger.Warn("Failed to set NLS_TIMESTAMP_TZ_FORMAT", zap.Error(err))
		}
	}

	// Read CSV file
	filename := fmt.Sprintf("%s.%s.csv", strings.ToLower(tbl.TableSchema), strings.ToLower(tbl.TableName))
	filePath := filepath.Join(imp.cfg.SourceDir, filename)
	f, openErr := os.Open(filePath)
	if openErr != nil {
		result.Err = fmt.Errorf("open CSV: %w", openErr)
		return result
	}
	defer f.Close()

	reader := csv.NewReader(f)
	reader.LazyQuotes = true
	reader.TrimLeadingSpace = true

	// Read header
	header, err := reader.Read()
	if err != nil {
		result.Err = fmt.Errorf("read header: %w", err)
		return result
	}

	// Read all rows
	var allRows [][]string
	for {
		record, err := reader.Read()
		if err != nil {
			if err.Error() == "EOF" {
				break
			}
			result.Err = fmt.Errorf("read CSV: %w", err)
			return result
		}
		allRows = append(allRows, record)
	}

	result.Expected = int64(len(allRows))
	if result.Expected == 0 {
		imp.logger.Info("No data to import", zap.String("table", key))
		return result
	}

	// Build INSERT statement
	quotedCols := make([]string, len(header))
	for i, h := range header {
		quotedCols[i] = imp.quoteIdent(h)
	}
	placeholders := imp.buildPlaceholders(len(header))

	insertSQL := fmt.Sprintf("INSERT INTO %s.%s (%s) VALUES (%s)",
		imp.quoteIdent(targetSchema), imp.quoteIdent(tbl.TableName),
		strings.Join(quotedCols, ", "),
		strings.Join(placeholders, ", "),
	)

	// Note: TRUNCATE is handled by ImportTables' pre-pass (truncateUnits),
	// which orders children before parents so live FKs never block it.

	if imp.cfg.DisableConstraints || imp.cfg.DisableTriggers {
		disableStmts, enableStmts := imp.guardStatements(ctx, conn, targetSchema, tbl.TableName)
		for _, stmt := range disableStmts {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				imp.logger.Warn("disable guard failed", zap.String("sql", stmt), zap.Error(err))
			}
		}
		enableCtx := context.WithoutCancel(ctx)
		defer func() {
			for _, stmt := range enableStmts {
				if _, err := conn.ExecContext(enableCtx, stmt); err != nil {
					imp.logger.Warn("enable guard failed", zap.String("sql", stmt), zap.Error(err))
				}
			}
		}()
	}

	if imp.cfg.DropIndexes && imp.cfg.IndexDDL != nil {
		dropStmts, recreateStmts := imp.cfg.IndexDDL(tbl)
		for _, stmt := range dropStmts {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				imp.logger.Warn("drop index failed", zap.String("sql", stmt), zap.Error(err))
			}
		}
		recreateCtx := context.WithoutCancel(ctx)
		defer func() {
			for _, stmt := range recreateStmts {
				if _, err := conn.ExecContext(recreateCtx, stmt); err != nil {
					imp.logger.Warn("recreate index failed", zap.String("sql", stmt), zap.Error(err))
				}
			}
		}()
	}

	// Convert all CSV values up front so the insert loop only deals with
	// batching and execution.
	valsRows := make([][]any, 0, len(allRows))
	rowIndexes := make([]int, 0, len(allRows))
	for i, row := range allRows {
		vals, err := imp.convertRow(tbl, header, row)
		if err != nil {
			result.Errors++
			if imp.cfg.ErrorPolicy == "stop" {
				result.Err = fmt.Errorf("row %d: %w", i, err)
				return result
			}
			result.Skipped++
			imp.logger.Warn("Skipping row (value conversion)", zap.Int("row", i), zap.Error(err))
			if imp.maxErrorsReached(&result) {
				result.Err = fmt.Errorf("max errors (%d) reached", imp.cfg.MaxErrors)
				return result
			}
			continue
		}
		valsRows = append(valsRows, vals)
		rowIndexes = append(rowIndexes, i)
	}

	// PostgreSQL COPY fast path (optional). COPY is all-or-nothing, so on any
	// failure we fall back to the batched INSERT engine which supports the
	// row-level error policies.
	if imp.useCopyFastPath() && len(valsRows) > 0 {
		if err := imp.importViaCopy(ctx, conn, targetSchema, tbl.TableName, header, valsRows, rowIndexes, &result); err != nil {
			imp.logger.Warn("COPY fast path failed; falling back to batched INSERT",
				zap.String("table", key), zap.Error(err))
		} else {
			result.Duration = time.Since(start)
			imp.logger.Info("Import completed (COPY)",
				zap.String("table", key),
				zap.Int64("expected", result.Expected),
				zap.Int64("actual", result.Actual),
				zap.Duration("elapsed", result.Duration),
			)
			return result
		}
	}

	// Insert in batches with transaction control
	var (
		skipped     = &result.Skipped
		errCount    = &result.Errors
		inserted    int64
		pendingInTx int64
		tx          *sql.Tx
	)

	beginTx := func() error {
		var e error
		tx, e = conn.BeginTx(ctx, nil)
		pendingInTx = 0
		return e
	}
	commitTx := func() error {
		if tx == nil {
			return nil
		}
		e := tx.Commit()
		tx = nil
		return e
	}
	rollbackTx := func() {
		if tx != nil {
			tx.Rollback()
			tx = nil
			inserted -= pendingInTx
			pendingInTx = 0
		}
	}

	if err := beginTx(); err != nil {
		result.Err = fmt.Errorf("begin transaction: %w", err)
		return result
	}

	handleRowError := func(rowIndex int, execErr error) (stop bool) {
		*errCount++
		switch imp.cfg.ErrorPolicy {
		case "stop":
			rollbackTx()
			result.Err = fmt.Errorf("row %d: %w", rowIndex, execErr)
			return true
		case "skip_row":
			*skipped++
			imp.logger.Warn("Skipping row", zap.Int("row", rowIndex), zap.Error(execErr))
			return imp.maxErrorsReached(&result)
		default: // log_only
			imp.logger.Warn("Row error (continuing)", zap.Int("row", rowIndex), zap.Error(execErr),
				zap.String("sql", insertSQL), zap.Any("args_row0", firstArgsAt(valsRows, 0)))
			return false
		}
	}

	useMultiRow := imp.useMultiRowInsert()
	chunkSize := imp.statementBatchRows(len(header), useMultiRow)
	if chunkSize <= 0 {
		chunkSize = 1
	}

	var stmt *sql.Stmt
	if !useMultiRow {
		var perr error
		stmt, perr = tx.PrepareContext(ctx, insertSQL)
		if perr != nil {
			rollbackTx()
			result.Err = fmt.Errorf("prepare insert: %w", perr)
			return result
		}
	}

	maxErrorsStop := false
	var lastProgress time.Time
	for pos := 0; pos < len(valsRows); {
		select {
		case <-ctx.Done():
			if stmt != nil {
				stmt.Close()
			}
			rollbackTx()
			result.Err = ctx.Err()
			return result
		default:
		}

		// Mid-table progress (total is known: all rows are read up front).
		if time.Since(lastProgress) >= imp.cfg.ProgressInterval {
			fmt.Fprintf(imp.cfg.ProgressOut, "  ↳ %s: %d / %d rows (%d%%)…\n",
				key, inserted, result.Expected, int(100*inserted/max64(result.Expected, 1)))
			lastProgress = time.Now()
		}

		if useMultiRow {
			end := pos + chunkSize
			if end > len(valsRows) {
				end = len(valsRows)
			}
			chunk := valsRows[pos:end]
			batchSQL := imp.buildMultiRowInsert(targetSchema, tbl.TableName, quotedCols, len(chunk), len(header))
			args := make([]any, 0, len(chunk)*len(header))
			for _, vals := range chunk {
				args = append(args, vals...)
			}

			// The savepoint keeps earlier rows of this transaction intact when
			// the batch fails (required on PostgreSQL, where any statement
			// error aborts the whole transaction).
			tx.ExecContext(ctx, "SAVEPOINT owl_batch")
			_, execErr := tx.ExecContext(ctx, batchSQL, args...)
			if execErr == nil {
				tx.ExecContext(ctx, "RELEASE SAVEPOINT owl_batch")
				inserted += int64(len(chunk))
				pendingInTx += int64(len(chunk))
				pos = end
			} else {
				tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT owl_batch")
				if isPlaceholderLimitError(execErr) && len(chunk) > 1 {
					chunkSize = len(chunk) / 2
					continue
				}
				if imp.cfg.ErrorPolicy == "stop" {
					*errCount++
					rollbackTx()
					result.Err = fmt.Errorf("row %d: %w", rowIndexes[pos], execErr)
					result.Actual = inserted
					return result
				}
				// Salvage the chunk row by row so only the genuinely bad rows
				// are skipped.
				ok, stop := imp.salvageChunk(ctx, tx, insertSQL, chunk, rowIndexes[pos:end], handleRowError)
				inserted += ok
				pendingInTx += ok
				pos = end
				if stop {
					rollbackTx()
					if result.Err == nil && imp.cfg.MaxErrors > 0 && *errCount >= int64(imp.cfg.MaxErrors) {
						result.Err = fmt.Errorf("max errors (%d) reached", imp.cfg.MaxErrors)
					}
					result.Actual = inserted
					return result
				}
			}
		} else {
			vals := valsRows[pos]
			_, execErr := stmt.ExecContext(ctx, vals...)
			if execErr != nil {
				if handleRowError(rowIndexes[pos], execErr) {
					maxErrorsStop = true
					if result.Err == nil && imp.cfg.MaxErrors > 0 && *errCount >= int64(imp.cfg.MaxErrors) {
						result.Err = fmt.Errorf("max errors (%d) reached", imp.cfg.MaxErrors)
					}
					break
				}
			} else {
				inserted++
				pendingInTx++
			}
			pos++
		}

		if pendingInTx >= int64(imp.cfg.CommitInterval) {
			if stmt != nil {
				stmt.Close()
				stmt = nil
			}
			if err := commitTx(); err != nil {
				result.Err = fmt.Errorf("commit at row %d: %w", inserted, err)
				result.Actual = inserted
				return result
			}
			imp.logger.Debug("Committed", zap.Int64("rows", inserted), zap.String("table", key))
			if err := beginTx(); err != nil {
				result.Err = fmt.Errorf("begin tx after commit: %w", err)
				result.Actual = inserted
				return result
			}
			if !useMultiRow {
				var perr error
				stmt, perr = tx.PrepareContext(ctx, insertSQL)
				if perr != nil {
					rollbackTx()
					result.Err = fmt.Errorf("re-prepare insert: %w", perr)
					result.Actual = inserted
					return result
				}
			}
		}
	}
	if maxErrorsStop {
		if stmt != nil {
			stmt.Close()
		}
		result.Actual = inserted
		result.Duration = time.Since(start)
		return result
	}

	if stmt != nil {
		stmt.Close()
	}
	// Final commit
	if err := commitTx(); err != nil {
		result.Err = fmt.Errorf("final commit: %w", err)
		return result
	}

	result.Actual = inserted
	result.Duration = time.Since(start)

	imp.logger.Info("Import completed",
		zap.String("table", key),
		zap.Int64("expected", result.Expected),
		zap.Int64("actual", result.Actual),
		zap.Int64("skipped", result.Skipped),
		zap.Duration("elapsed", result.Duration),
	)

	return result
}

func (imp *Importer) isNullValue(v string) bool {
	if v == imp.cfg.CSVNullMarker {
		return true
	}
	for _, n := range imp.cfg.NullIf {
		if v == n {
			return true
		}
	}
	for _, n := range imp.cfg.NullIdentifiers {
		if imp.cfg.NullIdentifiersCaseSensitive {
			if v == n {
				return true
			}
		} else if strings.EqualFold(v, n) {
			return true
		}
	}
	if imp.nullRe != nil && imp.nullRe.MatchString(v) {
		return true
	}
	if imp.cfg.OracleEmptyStringIsNull && imp.isOracle() && v == "" {
		return true
	}
	return false
}

func (imp *Importer) isNumericColumn(tbl *md.TableDef, columnName string) bool {
	for _, col := range tbl.GetColumns() {
		if strings.EqualFold(col.ColumnName, columnName) {
			switch strings.ToUpper(strings.TrimSpace(col.DataType)) {
			case "NUMBER", "NUMERIC", "DECIMAL", "DEC", "INT", "INTEGER", "BIGINT", "SMALLINT", "TINYINT", "MEDIUMINT", "FLOAT", "DOUBLE", "REAL":
				return true
			}
		}
	}
	return false
}

func isZeroNumeric(v string) bool {
	t := strings.TrimSpace(v)
	return t == "0" || t == "0.0"
}

func truncateDatetimeToTarget(v string, col *md.ColumnDef) string {
	if col == nil {
		return v
	}
	dt := strings.ToUpper(strings.TrimSpace(col.DataType))
	if dt == "DATE" && len(v) >= 19 && v[10] == ' ' {
		return v[:10]
	}
	if strings.HasPrefix(dt, "TIMESTAMP") && col.DataScale == 0 && !strings.Contains(dt, "TIME ZONE") {
		// Both spellings the pipeline writes: yyyy-MM-dd HH:mm:ss (the
		// fraction starts at 19) and the compact yyyyMMddHHmmss (at 14). A
		// zoned column is left alone: dropping the offset would move the
		// instant.
		if dot := strings.IndexByte(v, '.'); dot == 19 || dot == 14 {
			return v[:dot]
		}
	}
	return v
}

// transformValue applies data transformations to a CSV value before INSERT.
func (imp *Importer) transformValue(v string) any {
	return imp.transformValueWithFormat(v, imp.cfg.DateTimeFormat)
}

// datetimeFormatFor resolves the compact datetime template for one value:
// the column override ("SCHEMA.TABLE.COLUMN") wins, then the global setting.
func (imp *Importer) datetimeFormatFor(tbl *md.TableDef, header []string, j int) string {
	if len(imp.cfg.ColumnDatetimeFormats) == 0 || j >= len(header) {
		return imp.cfg.DateTimeFormat
	}
	if tbl != nil {
		key := strings.ToUpper(strings.TrimSpace(tbl.TableSchema) + "." + strings.TrimSpace(tbl.TableName) + "." + strings.TrimSpace(header[j]))
		if f, ok := imp.cfg.ColumnDatetimeFormats[key]; ok {
			return f
		}
	}
	return imp.cfg.DateTimeFormat
}

// transformValueWithFormat is transformValue with an explicit datetime
// template (per-column override resolves before the global default).
func (imp *Importer) transformValueWithFormat(v, datetimeFormat string) any {
	s := v

	// Decode from source encoding to UTF-8 if configured
	if imp.dec != nil {
		decoded, err := imp.dec.String(s)
		if err != nil {
			// Fallback to original on decode error
			imp.logger.Warn("Encoding decode failed, using original", zap.Error(err))
		} else {
			s = decoded
		}
	}

	// Trim strings
	if imp.cfg.TrimStrings {
		s = strings.TrimSpace(s)
	}

	if datetimeFormat != "" {
		if converted, ok := convertCompactDatetime(datetimeFormat, s); ok {
			return converted
		}
	}
	for _, fallback := range imp.cfg.DateTimeFormatFallback {
		if converted, ok := convertCompactDatetime(fallback, s); ok {
			return converted
		}
	}

	return s
}

// compactDatetimeTail is what may follow a compact yyyyMMddHHmmss timestamp:
// sub-second digits and a zone offset, as the exporter writes them for a
// TIMESTAMP that keeps its fraction or its zone.
var compactDatetimeTail = regexp.MustCompile(`^(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?$`)

func convertCompactDatetime(format, s string) (string, bool) {
	switch format {
	case "yyyyMMddHHmmss":
		if len(s) >= 14 && isAllDigits(s[:14]) && compactDatetimeTail.MatchString(s[14:]) {
			return fmt.Sprintf("%s-%s-%s %s:%s:%s%s", s[0:4], s[4:6], s[6:8], s[8:10], s[10:12], s[12:14], s[14:]), true
		}
	case "yyyyMMdd":
		if len(s) == 8 && isAllDigits(s) {
			return fmt.Sprintf("%s-%s-%s", s[0:4], s[4:6], s[6:8]), true
		}
	}
	return "", false
}

func isAllDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func (imp *Importer) needsNumericBoolean(tbl *md.TableDef, columnName string) bool {
	if !imp.isMySQL() && !imp.isOracle() {
		return false
	}
	for _, col := range tbl.GetColumns() {
		if strings.EqualFold(col.ColumnName, columnName) {
			return strings.EqualFold(col.DataType, "boolean")
		}
	}
	return false
}

func numericBooleanValue(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "t", "yes", "y":
		return "1"
	case "false", "f", "no", "n":
		return "0"
	default:
		return v
	}
}

func (imp *Importer) isBinaryColumn(tbl *md.TableDef, columnName string) bool {
	for _, col := range tbl.GetColumns() {
		if strings.EqualFold(col.ColumnName, columnName) {
			switch strings.ToUpper(strings.TrimSpace(col.DataType)) {
			case "BLOB", "BYTEA", "RAW", "BINARY", "VARBINARY":
				return true
			}
		}
	}
	return false
}

func (imp *Importer) quoteIdent(name string) string {
	if imp.cfg.NoQuoteIdentifiers {
		return name
	}
	if registry.IsBCompatMySQL(imp.cfg.TargetDBType) {
		// dolphin(B 模式)把 DDL 路径的标识符全部折叠为小写（见
		// registry.IsBCompatMySQL）；数据路径用裸小写名与之一致。
		return strings.ToLower(name)
	}
	if imp.isMySQL() {
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` // PostgreSQL/Oracle-style
}
