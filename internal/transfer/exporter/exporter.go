package exporter

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/cangyunye/go-owl-migrate/internal/dbconn"
	"github.com/cangyunye/go-owl-migrate/internal/generator"
	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
	"github.com/cangyunye/owljdbc"
)

// Config holds exporter configuration.
type Config struct {
	OutputDir            string
	Format               string // csv
	CSVDelimiter         string
	CSVQuoteChar         string
	CSVNullRep           string
	CSVHeader            bool
	CSVLineTerminator    string
	CSVEscapeChar        string
	CSVEncoding          string
	CSVNullOverrides     map[string]string
	CSVEmptyStringToNull bool
	PageSize             int
	MaxWorkers           int
	DBType               string // oracle/postgres/mysql
	// PlaceholderFamily overrides dialect-derived bind placeholders:
	// "qmark" (?), "colon" (:N) or "dollar" ($N). Used for OceanBase Oracle
	// tenants reached over the MySQL wire protocol.
	PlaceholderFamily string
	// Filters maps table patterns to literal WHERE fragments (see
	// filters.go for resolution and the conditional-COUNT gate).
	Filters map[string]string
	// FiltersCheck: "count" (default) runs the gate, "off" skips it.
	FiltersCheck string
	// ColumnRenames mirrors config export.columns.rename (pattern →
	// {source column: output name}) so column alignment can map a renamed
	// output name back to its live source column.
	ColumnRenames map[string]map[string]string
	Logger        *zap.Logger
	// ProgressOut receives human-readable mid-table progress lines
	// ("  ↳ S.T: 120,000 rows (24 batches)…"), throttled so a big table
	// never leaves the terminal silent. Defaults to os.Stderr — it also
	// lands in web job output, which captures stderr. zap stays structured.
	ProgressOut io.Writer
	// ProgressInterval throttles the progress lines (default 5s).
	ProgressInterval time.Duration
}

// Exporter reads data from a database and writes to files.
type Exporter struct {
	db     *sql.DB
	cfg    Config
	logger *zap.Logger

	// filterCounts caches the conditional-COUNT gate results
	// (lowercase "schema.table" → expected rows), keyed per run.
	filterCounts map[string]int64

	oracleDetectOnce sync.Once
	oracleLegacy     bool
}

// New creates a new Exporter.
func New(db *sql.DB, cfg Config) *Exporter {
	if cfg.Logger == nil {
		cfg.Logger = zap.NewNop()
	}
	if cfg.ProgressOut == nil {
		cfg.ProgressOut = os.Stderr
	}
	if cfg.ProgressInterval <= 0 {
		cfg.ProgressInterval = 5 * time.Second
	}
	if cfg.PageSize == 0 {
		cfg.PageSize = 5000
	}
	if cfg.CSVDelimiter == "" {
		cfg.CSVDelimiter = ","
	}
	if cfg.CSVQuoteChar == "" {
		cfg.CSVQuoteChar = "\""
	}
	if cfg.CSVNullRep == "" {
		cfg.CSVNullRep = "\\N"
	}
	if cfg.CSVLineTerminator == "" {
		cfg.CSVLineTerminator = "\n"
	}
	return &Exporter{db: db, cfg: cfg, logger: cfg.Logger, filterCounts: map[string]int64{}}
}

// TableResult holds the result of exporting one table.
type TableResult struct {
	Schema     string
	Table      string
	Rows       int64
	Batches    int
	Duration   time.Duration
	OutputFile string
	Error      error
	// Expected is the conditional-COUNT gate's source-side row count for the
	// applied filter (0 when no filter or the gate is off). Rows should equal
	// it; a mismatch is logged as drift.
	Expected int64
}

// ExportTables exports multiple tables, optionally in parallel.
func (e *Exporter) ExportTables(ctx context.Context, tables []*md.TableDef, primaryKeys map[string][]string) ([]TableResult, error) {
	if err := os.MkdirAll(e.cfg.OutputDir, 0755); err != nil {
		return nil, fmt.Errorf("create output dir: %w", err)
	}

	workers := e.cfg.MaxWorkers
	if workers <= 0 {
		workers = 1
	}
	if workers > len(tables) {
		workers = len(tables)
	}

	// Table queue
	tableCh := make(chan *md.TableDef, len(tables))
	for _, t := range tables {
		tableCh <- t
	}
	close(tableCh)

	var (
		results []TableResult
		mu      sync.Mutex
		wg      sync.WaitGroup
	)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for tbl := range tableCh {
				select {
				case <-ctx.Done():
					return
				default:
				}

				result := e.exportOneTable(ctx, tbl, primaryKeys)
				mu.Lock()
				results = append(results, result)
				mu.Unlock()
			}
		}()
	}

	wg.Wait()
	return results, nil
}

func (e *Exporter) exportOneTable(ctx context.Context, tbl *md.TableDef, primaryKeys map[string][]string) TableResult {
	start := time.Now()
	key := fmt.Sprintf("%s.%s", tbl.TableSchema, tbl.TableName)
	result := TableResult{Schema: tbl.TableSchema, Table: tbl.TableName}

	e.logger.Info("Export started",
		zap.String("table", key),
		zap.Int("page_size", e.cfg.PageSize),
	)

	if e.isOracle() {
		e.detectOraclePagination(ctx)
	}

	// Get column info from DB
	dbCols, err := e.getColumns(ctx, tbl)
	if err != nil {
		result.Error = fmt.Errorf("get columns: %w", err)
		return result
	}
	// 列对齐：以表定义为准（applyColumnProjection 后 def 顺序=配置顺序、
	// 名=改名后名；未投影时=源列序）。SQL 引用源名，输出头用 def 名。
	columns, sqlNames, err := e.alignColumnsToDef(tbl, dbCols)
	if err != nil {
		result.Error = err
		return result
	}

	pkCols := primaryKeys[key]
	if len(pkCols) == 0 {
		e.logger.Warn("table has no primary key; using OFFSET pagination which may miss or duplicate rows if the table is written concurrently",
			zap.String("table", key),
		)
	}
	// Build the format-aware output writer (csv / insert.sql / xlsx). The
	// paged streaming loop below is format-agnostic: writers consume
	// WriteHeader/WriteRow, so sql and xlsx honor --format here just like the
	// offline ExportTablesFromData path.
	writer, err := e.createWriter(tbl, columns)
	if err != nil {
		result.Error = fmt.Errorf("create writer: %w", err)
		return result
	}
	// The writer owns the output file; make sure error exits don't leak it —
	// nor leave it behind. A file cut short at a failed batch is
	// indistinguishable from a complete one to whatever consumes the
	// directory next (import, the artifact archive, a downstream job), so a
	// failed table leaves no output at all.
	defer func() {
		if result.Error != nil {
			_ = writer.Close()
			if p := writer.OutputFile(); p != "" {
				if rerr := os.Remove(p); rerr != nil && !os.IsNotExist(rerr) {
					e.logger.Warn("cannot remove the partial export", zap.String("file", p), zap.Error(rerr))
				}
			}
		}
	}()

	// Write header
	if e.cfg.CSVHeader {
		if err := writer.WriteHeader(columns); err != nil {
			result.Error = fmt.Errorf("write header: %w", err)
			return result
		}
	}

	// Batch read using cursor-based pagination
	var (
		totalRows    int64
		batches      int
		lastVals     []any
		lastProgress time.Time
	)

	for {
		select {
		case <-ctx.Done():
			result.Error = ctx.Err()
			return result
		default:
		}

		offset := 0
		if len(pkCols) == 0 {
			offset = int(totalRows)
		}
		rows, newLast, err := e.fetchBatch(ctx, tbl, columns, sqlNames, pkCols, lastVals, offset)
		if err != nil {
			result.Error = fmt.Errorf("fetch batch %d: %w", batches, err)
			return result
		}
		if len(rows) == 0 {
			break
		}

		for _, row := range rows {
			if err := writer.WriteRow(row, columns); err != nil {
				result.Error = fmt.Errorf("write row: %w", err)
				return result
			}
		}

		totalRows += int64(len(rows))
		batches++
		lastVals = newLast

		// Mid-table progress so a long export doesn't look hung.
		if time.Since(lastProgress) >= e.cfg.ProgressInterval {
			fmt.Fprintf(e.cfg.ProgressOut, "  ↳ %s: %d rows (%d batches)…\n", key, totalRows, batches)
			lastProgress = time.Now()
		}

		if len(rows) < e.cfg.PageSize {
			break
		}
	}

	if err := writer.Close(); err != nil {
		result.Error = fmt.Errorf("close writer: %w", err)
		return result
	}

	result.Rows = totalRows
	result.Batches = batches
	result.Duration = time.Since(start)
	result.OutputFile = writer.OutputFile()
	result.Expected = e.filterCountFor(tbl.TableSchema, tbl.TableName)
	if result.Expected > 0 && result.Expected != result.Rows {
		e.logger.Warn("exported row count differs from the filter-gate COUNT; the predicate may be non-deterministic or rows changed concurrently",
			zap.String("table", key),
			zap.Int64("gate_count", result.Expected),
			zap.Int64("exported", result.Rows))
	}

	e.logger.Info("Export completed",
		zap.String("table", key),
		zap.Int64("rows", totalRows),
		zap.Int("batches", batches),
		zap.Duration("elapsed", result.Duration),
	)

	return result
}

// ExportTablesFromData exports data from offline sources (CSV or XLSX) using ExportWriter.
// Unlike ExportTables, this does not require a database connection.
func (e *Exporter) ExportTablesFromData(tables []*DataTable) ([]TableResult, error) {
	if err := os.MkdirAll(e.cfg.OutputDir, 0755); err != nil {
		return nil, fmt.Errorf("create output dir: %w", err)
	}

	var results []TableResult
	for _, dt := range tables {
		result := e.exportOneDataTable(dt)
		results = append(results, result)
	}
	return results, nil
}

func (e *Exporter) exportOneDataTable(dt *DataTable) TableResult {
	start := time.Now()
	result := TableResult{Schema: dt.Table.TableSchema, Table: dt.Table.TableName}
	writer, err := e.createWriter(dt.Table, dt.Columns)
	if err != nil {
		result.Error = fmt.Errorf("create writer: %w", err)
		return result
	}

	if err := writer.WriteHeader(dt.Columns); err != nil {
		result.Error = fmt.Errorf("write header: %w", err)
		return result
	}

	for _, row := range dt.Rows {
		if err := writer.WriteRow(row, dt.Columns); err != nil {
			result.Error = fmt.Errorf("write row: %w", err)
			return result
		}
	}

	if err := writer.Close(); err != nil {
		result.Error = fmt.Errorf("close writer: %w", err)
		return result
	}

	result.Rows = int64(len(dt.Rows))
	result.Batches = 1
	result.Duration = time.Since(start)
	result.OutputFile = writer.OutputFile()
	return result
}

// createWriter creates an ExportWriter for the given table based on the exporter config.
func (e *Exporter) createWriter(tbl *md.TableDef, columns []ColumnInfo) (ExportWriter, error) {
	ext := "csv"
	delim := e.cfg.CSVDelimiter
	quote := e.cfg.CSVQuoteChar
	nullRep := e.cfg.CSVNullRep
	term := e.cfg.CSVLineTerminator
	header := e.cfg.CSVHeader

	switch strings.ToLower(e.cfg.Format) {
	case "sql":
		ext = "insert.sql"
		// SQL writer needs dialect info — default to postgres
		dialect := e.cfg.DBType
		if dialect == "" {
			dialect = "postgres"
		}
		return &sqlWriter{
			path:       filepath.Join(e.cfg.OutputDir, fmt.Sprintf("%s.%s.%s", strings.ToLower(tbl.TableSchema), strings.ToLower(tbl.TableName), ext)),
			schema:     tbl.TableSchema,
			table:      tbl.TableName,
			quoter:     generator.GetQuoter(dialect, false),
			dialect:    dialect,
			nullMarker: nullRep,
			batchSize:  100,
		}, nil
	case "xlsx":
		ext = "xlsx"
		return &xlsxWriter{
			path:   filepath.Join(e.cfg.OutputDir, fmt.Sprintf("%s.%s.%s", strings.ToLower(tbl.TableSchema), strings.ToLower(tbl.TableName), ext)),
			schema: tbl.TableSchema,
			table:  tbl.TableName,
		}, nil
	default: // csv / tsv
		if strings.ToLower(e.cfg.Format) == "tsv" {
			// tsv 只改写分隔符/换行/扩展名，引号转义与 null 表示沿用 csv 配置。
			ext = "tsv"
			delim = "\t"
			term = "\n"
		}
		cw := &csvWriter{
			path:              filepath.Join(e.cfg.OutputDir, fmt.Sprintf("%s.%s.%s", strings.ToLower(tbl.TableSchema), strings.ToLower(tbl.TableName), ext)),
			delim:             delim,
			quote:             quote,
			escape:            e.cfg.CSVEscapeChar,
			nullRep:           nullRep,
			term:              term,
			header:            header,
			nullOverrides:     e.cfg.CSVNullOverrides,
			emptyStringToNull: e.cfg.CSVEmptyStringToNull,
		}
		if enc := encodingByName(e.cfg.CSVEncoding); enc != nil {
			cw.enc = enc.NewEncoder()
		}
		return cw, nil
	}
}

// ColumnInfo is lightweight column metadata from the database.
type ColumnInfo struct {
	Name     string
	TypeName string
	Nullable bool
}

func (e *Exporter) getColumns(ctx context.Context, tbl *md.TableDef) ([]ColumnInfo, error) {
	query := fmt.Sprintf("SELECT * FROM %s.%s WHERE 1=0",
		e.schemaIdent(tbl.TableSchema), e.quoteIdent(tbl.TableName))
	if e.logger != nil {
		e.logger.Debug("exporter.get_columns",
			zap.String("table", tbl.TableSchema+"."+tbl.TableName),
			zap.String("sql", query),
		)
	}
	rows, err := e.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("probe columns (%s): %w", query, err)
	}
	defer rows.Close()

	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}

	columns := make([]ColumnInfo, len(colTypes))
	for i, ct := range colTypes {
		nullable := true
		if n, ok := ct.Nullable(); ok {
			nullable = n
		}
		columns[i] = ColumnInfo{
			Name:     ct.Name(),
			TypeName: ct.DatabaseTypeName(),
			Nullable: nullable,
		}
	}
	return columns, nil
}

// alignColumnsToDef maps the live database column list onto the table
// definition: the def's column order and names (post projection/rename)
// define the output, while SQL keeps the database-side names. When the def
// carries no columns the DB list passes through unchanged.
func (e *Exporter) alignColumnsToDef(tbl *md.TableDef, dbCols []ColumnInfo) ([]ColumnInfo, []string, error) {
	// 反查表：输出名(改名后) → 源列名
	outToSource := map[string]string{}
	if ren, ok, err := ResolvePatternKey(e.cfg.ColumnRenames, tbl.TableSchema, tbl.TableName); err != nil {
		return nil, nil, err
	} else if ok {
		for src, out := range ren {
			outToSource[strings.ToLower(out)] = src
		}
	}
	if len(tbl.Columns) == 0 {
		names := make([]string, len(dbCols))
		for i, c := range dbCols {
			names[i] = c.Name
		}
		return dbCols, names, nil
	}
	byLower := make(map[string]ColumnInfo, len(dbCols))
	for _, c := range dbCols {
		byLower[strings.ToLower(c.Name)] = c
	}
	out := make([]ColumnInfo, 0, len(tbl.Columns))
	sqlNames := make([]string, 0, len(tbl.Columns))
	for _, dc := range tbl.Columns {
		dbc, ok := byLower[strings.ToLower(dc.ColumnName)]
		if !ok {
			// 改名后的输出名：经 rename 反查源列名再试一次
			if src, isRenamed := outToSource[strings.ToLower(dc.ColumnName)]; isRenamed {
				if dbc, ok := byLower[strings.ToLower(src)]; ok {
					out = append(out, ColumnInfo{Name: dc.ColumnName, TypeName: columnTypeName(dbc.TypeName, dc.DataType), Nullable: dbc.Nullable})
					sqlNames = append(sqlNames, dbc.Name)
					continue
				}
			}
			avail := make([]string, 0, len(dbCols))
			for _, c := range dbCols {
				avail = append(avail, c.Name)
			}
			return nil, nil, fmt.Errorf("table %s.%s: metadata column %q not found in the live source (available: %s)",
				tbl.TableSchema, tbl.TableName, dc.ColumnName, strings.Join(avail, ", "))
		}
		out = append(out, ColumnInfo{Name: dc.ColumnName, TypeName: columnTypeName(dbc.TypeName, dc.DataType), Nullable: dbc.Nullable})
		sqlNames = append(sqlNames, dbc.Name)
	}
	return out, sqlNames, nil
}

// columnTypeName is the type a writer sees for one exported column: the live
// driver's report, or the catalog type of the table definition when the driver
// names none. The owljdbc agent driver reports no column types
// (RowsColumnTypeDatabaseTypeName is not implemented), so every agent-channel
// export used to see "" — binary columns were written as raw bytes instead of
// hex, and a zoned timestamp could not be told from a plain one.
func columnTypeName(reported, catalog string) string {
	if strings.TrimSpace(reported) != "" {
		return reported
	}
	return catalog
}

func (e *Exporter) isMySQL() bool {
	t := strings.ToLower(e.cfg.DBType)
	if f := owljdbc.ProfileFamily(t); f != "" {
		return f == "mysql"
	}
	// openGauss / PanWeiDB use PG wire protocol ($N placeholders), not MySQL
	if t == "opengaussdb-mysql" || t == "panweidb-mysql" {
		return false
	}
	return t == "mysql" || t == "goldendb" || strings.HasSuffix(t, "-mysql")
}

func (e *Exporter) isOracle() bool {
	t := strings.ToLower(e.cfg.DBType)
	if f := owljdbc.ProfileFamily(t); f != "" {
		return f == "oracle"
	}
	// openGauss / PanWeiDB use PG wire protocol ($N placeholders), not Oracle's :N
	if t == "opengaussdb-oracle" || t == "panweidb-oracle" {
		return false
	}
	// dm / timesten 只能经 agent 通道，:N 由 sidecar BindRewriter 改写为 ?。
	return t == "oracle" || t == "dm" || t == "timesten" || strings.HasSuffix(t, "-oracle")
}

func (e *Exporter) isPostgres() bool {
	t := strings.ToLower(e.cfg.DBType)
	if f := owljdbc.ProfileFamily(t); f != "" {
		return f == "postgres"
	}
	return t == "postgres" || t == "postgresql" ||
		t == "opengaussdb" || t == "opengaussdb-mysql" || t == "opengaussdb-oracle" ||
		t == "panweidb" || t == "panweidb-mysql" || t == "panweidb-oracle"
}

func (e *Exporter) limitClause() string {
	return e.pageLimitClause(0)
}

func (e *Exporter) pageLimitClause(offset int) string {
	if e.isOracle() {
		if offset <= 0 {
			return fmt.Sprintf("FETCH NEXT %d ROWS ONLY", e.cfg.PageSize)
		}
		return fmt.Sprintf("OFFSET %d ROWS FETCH NEXT %d ROWS ONLY", offset, e.cfg.PageSize)
	}
	if offset <= 0 {
		return fmt.Sprintf("LIMIT %d", e.cfg.PageSize)
	}
	return fmt.Sprintf("LIMIT %d OFFSET %d", e.cfg.PageSize, offset)
}

func (e *Exporter) placeholder(idx int) string {
	switch e.cfg.PlaceholderFamily {
	case "qmark":
		return "?"
	case "colon":
		return fmt.Sprintf(":%d", idx+1)
	case "dollar":
		return fmt.Sprintf("$%d", idx+1)
	}
	if e.isOracle() {
		return fmt.Sprintf(":%d", idx+1)
	}
	if e.isPostgres() {
		return fmt.Sprintf("$%d", idx+1)
	}
	return "?"
}

func (e *Exporter) fetchBatch(ctx context.Context, tbl *md.TableDef, columns []ColumnInfo, sqlNames []string, pkCols []string, lastVals []any, offset int) ([][]any, []any, error) {
	colNames := make([]string, len(sqlNames))
	colByName := make(map[string]string, len(sqlNames))
	for i, n := range sqlNames {
		colNames[i] = e.quoteIdent(n)
		colByName[strings.ToLower(n)] = n
	}

	// Resolve PK column names against actual column casing from DB
	resolvePK := func(pk string) string {
		if actual, ok := colByName[strings.ToLower(pk)]; ok {
			return actual
		}
		return pk
	}

	// Build ORDER BY clause using correctly-cased column names
	quotedPKs := make([]string, len(pkCols))
	for i, pk := range pkCols {
		quotedPKs[i] = e.quoteIdent(resolvePK(pk))
	}

	where, err := e.whereFor(tbl)
	if err != nil {
		return nil, nil, err
	}
	cursorVals, cursorToks := e.cursorBind(resolvePK, tbl, pkCols, lastVals)
	pred, bindToks, keyOf := e.keysetPredicate(quotedPKs, cursorToks, len(lastVals) > 0)
	query := e.pageQuery(tbl, colNames, quotedPKs, pkCols, pred, offset, where)
	if e.logger != nil {
		e.logger.Debug("exporter.fetch_batch",
			zap.String("table", tbl.TableSchema+"."+tbl.TableName),
			zap.Int("offset", offset),
			zap.Int("cursor_args", len(bindToks)),
			zap.String("sql", query),
		)
	}

	// The bind order follows the SQL text: a composite key on Oracle is bound
	// once per occurrence (see keysetPredicate).
	args := make([]any, len(bindToks))
	for k, key := range keyOf {
		if key < len(cursorVals) {
			args[k] = cursorVals[key]
		}
	}
	rows, err := e.db.QueryContext(ctx, query, args...)
	if err != nil {
		hint := ""
		if len(pkCols) > 1 && len(lastVals) > 0 {
			hint = " (composite PK cursor query failed; for distributed proxies like GoldenDB try export.batch.method: offset)"
		}
		return nil, nil, fmt.Errorf("%w%s [SQL: %s]", err, hint, query)
	}
	defer rows.Close()

	var results [][]any
	for rows.Next() {
		vals := make([]any, len(columns))
		ptrs := make([]any, len(columns))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, err
		}
		results = append(results, vals)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	// Get last values from the last row for cursor continuation
	var newLast []any
	if len(results) > 0 && len(pkCols) > 0 {
		lastRow := results[len(results)-1]
		newLast = make([]any, len(pkCols))
		// The result row mirrors sqlNames (the SELECT list order), so locate
		// each PK by its source DB name — matching against columns (the
		// projected/renamed output names) silently breaks keyset pagination
		// when a PK column is renamed: newLast stays nil, the next batch
		// filters `pk > NULL` to zero rows and the export stops after the
		// first page without an error. Fail loudly instead of truncating.
		for i, pkName := range pkCols {
			resolved := resolvePK(pkName)
			idx := -1
			for j, n := range sqlNames {
				if strings.EqualFold(n, resolved) {
					idx = j
					break
				}
			}
			if idx < 0 {
				return nil, nil, fmt.Errorf(
					"table %s.%s: 主键列 %q 不在导出列列表中，无法继续键集分页；请检查列投影/改名配置（include 需包含主键列）",
					tbl.TableSchema, tbl.TableName, pkName)
			}
			newLast[i] = lastRow[idx]
		}
	}

	return results, newLast, nil
}

// cursorBind prepares the keyset cursor of one page: the values to bind and
// what each is compared with. On Oracle a DATE or TIMESTAMP cursor must not
// be bound as a time: go-ora sends a parameter whose type the statement does
// not reveal as TIMESTAMP WITH TIME ZONE, the server reads it in the session
// time zone (the client's), and a value handed back on the UTC clock then
// moves by the client's offset — every page silently skips the rows of those
// hours after its cursor. The value travels as text behind an explicit
// conversion instead. Other families bind the time itself.
func (e *Exporter) cursorBind(resolvePK func(string) string, tbl *md.TableDef, pkCols []string, lastVals []any) ([]any, []string) {
	vals := make([]any, len(lastVals))
	toks := make([]string, len(pkCols))
	for i := range pkCols {
		toks[i] = e.placeholder(i)
	}
	copy(vals, lastVals)
	if !e.isOracle() {
		return vals, toks
	}
	for i, v := range lastVals {
		t, isTime := v.(time.Time)
		if !isTime || i >= len(pkCols) {
			continue
		}
		vals[i] = t.Format("2006-01-02 15:04:05.000000")
		toks[i] = "TO_TIMESTAMP(" + e.placeholder(i) + ", 'YYYY-MM-DD HH24:MI:SS.FF6')"
		if col := tbl.GetColumn(resolvePK(pkCols[i])); col != nil && strings.Contains(strings.ToUpper(col.DataType), "TIME ZONE") {
			vals[i] = t.Format("2006-01-02 15:04:05.000000 -07:00")
			toks[i] = "TO_TIMESTAMP_TZ(" + e.placeholder(i) + ", 'YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM')"
		}
	}
	return vals, toks
}

func (e *Exporter) detectOraclePagination(ctx context.Context) {
	e.oracleDetectOnce.Do(func() {
		e.oracleLegacy = !dbconn.OracleSupportsRowLimiting(ctx, e.db)
		if e.oracleLegacy {
			e.logger.Info("Oracle server lacks OFFSET/FETCH support; falling back to ROWNUM pagination")
		}
	})
}

func (e *Exporter) buildBatchQuery(tbl *md.TableDef, colNames, quotedPKs, pkCols []string, useCursor bool, offset int, where string) string {
	toks := make([]string, len(pkCols))
	for i := range pkCols {
		toks[i] = e.placeholder(i)
	}
	return e.batchQuery(tbl, colNames, quotedPKs, pkCols, toks, useCursor, offset, where)
}

// batchQuery is buildBatchQuery with the comparison of each cursor value
// given explicitly (see cursorBind).
func (e *Exporter) batchQuery(tbl *md.TableDef, colNames, quotedPKs, pkCols, cursorToks []string, useCursor bool, offset int, where string) string {
	pred, _, _ := e.keysetPredicate(quotedPKs, cursorToks, useCursor)
	return e.pageQuery(tbl, colNames, quotedPKs, pkCols, pred, offset, where)
}

// keysetPredicate renders the cursor predicate of one page from the per-key
// comparisons of cursorBind, and returns it with the bind tokens in SQL order
// and, for each token, the key it compares. The predicate is "" on the first
// page. A composite key is compared as a row value everywhere but Oracle:
// there ("A","B") > (:1,:2) is ORA-01796 "this operator cannot be used with
// lists", dameng rejects the syntax outright, and the second page of every
// composite-keyed table failed — so the tuple comparison is expanded into the
// equivalent lexicographic form (the shape diff uses):
//
//	(a, b, c) > (v1, v2, v3)  <=>  a >= v1 AND (a > v1
//	                                       OR (a = v1 AND b > v2)
//	                                       OR (a = v1 AND b = v2 AND c > v3))
//
// The leading column keeps a plain range predicate so the key index is still
// used, and each key is bound once per occurrence.
func (e *Exporter) keysetPredicate(quotedPKs, cursorToks []string, useCursor bool) (string, []string, []int) {
	if !useCursor || len(quotedPKs) == 0 {
		return "", nil, nil
	}
	if len(quotedPKs) == 1 {
		pred := fmt.Sprintf("%s > %s", quotedPKs[0], cursorToks[0])
		return pred, cursorToks[:1], []int{0}
	}
	tuple := fmt.Sprintf("(%s) > (%s)", strings.Join(quotedPKs, ", "), strings.Join(cursorToks, ", "))
	if !e.isOracle() {
		keyOf := make([]int, len(quotedPKs))
		for i := range keyOf {
			keyOf[i] = i
		}
		return tuple, cursorToks, keyOf
	}
	var (
		toks  []string
		keyOf []int
		// bind renders the comparison of key at the next bind index.
		bind = func(key int) string {
			tok := e.retok(cursorToks[key], key, len(toks))
			toks = append(toks, tok)
			keyOf = append(keyOf, key)
			return tok
		}
	)
	outer := bind(0)
	ors := make([]string, 0, len(quotedPKs))
	for i := range quotedPKs {
		terms := make([]string, 0, i+1)
		for j := 0; j < i; j++ {
			terms = append(terms, fmt.Sprintf("%s = %s", quotedPKs[j], bind(j)))
		}
		terms = append(terms, fmt.Sprintf("%s > %s", quotedPKs[i], bind(i)))
		ors = append(ors, "("+strings.Join(terms, " AND ")+")")
	}
	return fmt.Sprintf("(%s >= %s AND (%s))", quotedPKs[0], outer, strings.Join(ors, " OR ")), toks, keyOf
}

// retok re-numbers one key's comparison for another bind index. cursorBind
// rendered the token around the key's own placeholder ("TO_TIMESTAMP(:1, …)"
// on a temporal key, ":1" otherwise); the expanded predicate binds the same
// key more than once.
func (e *Exporter) retok(tok string, from, to int) string {
	return strings.Replace(tok, e.placeholder(from), e.placeholder(to), 1)
}

// pageQuery renders one page of a table: the user filter folded with the
// cursor predicate ("" on the first page).
func (e *Exporter) pageQuery(tbl *md.TableDef, colNames, quotedPKs, pkCols []string, pred string, offset int, where string) string {
	selectList := strings.Join(colNames, ", ")
	from := fmt.Sprintf("%s.%s", e.schemaIdent(tbl.TableSchema), e.quoteIdent(tbl.TableName))
	limit := e.limitClause()

	if e.isOracle() && e.oracleLegacy {
		return e.legacyPageQuery(selectList, from, quotedPKs, pkCols, pred, offset, where)
	}

	// whereClause folds the user filter with the pagination predicate; the
	// filter is sanitized (no ';', comments or binds) in resolveFilter.
	whereClause := func(pred string) string {
		switch {
		case where == "" && pred == "":
			return ""
		case where == "":
			return " WHERE " + pred
		case pred == "":
			return " WHERE " + where
		default:
			return " WHERE " + where + " AND " + pred
		}
	}

	if len(pkCols) == 0 {
		return fmt.Sprintf("SELECT %s FROM %s%s %s", selectList, from, whereClause(""), e.pageLimitClause(offset))
	}

	orderBy := strings.Join(quotedPKs, ", ")
	return fmt.Sprintf("SELECT %s FROM %s%s ORDER BY %s %s", selectList, from, whereClause(pred), orderBy, limit)
}

// buildOracleLegacyQuery renders Oracle 11g-compatible pagination using ROWNUM
// wrappers instead of the 12c OFFSET/FETCH syntax.
func (e *Exporter) buildOracleLegacyQuery(selectList, from string, colNames, quotedPKs, pkCols []string, useCursor bool, offset int, where string) string {
	toks := make([]string, len(pkCols))
	for i := range pkCols {
		toks[i] = e.placeholder(i)
	}
	return e.legacyQuery(selectList, from, colNames, quotedPKs, pkCols, toks, useCursor, offset, where)
}

// legacyQuery is buildOracleLegacyQuery with the comparison of each cursor
// value given explicitly (see cursorBind).
func (e *Exporter) legacyQuery(selectList, from string, colNames, quotedPKs, pkCols, cursorToks []string, useCursor bool, offset int, where string) string {
	pred, _, _ := e.keysetPredicate(quotedPKs, cursorToks, useCursor)
	return e.legacyPageQuery(selectList, from, quotedPKs, pkCols, pred, offset, where)
}

// legacyPageQuery is pageQuery for Oracle releases without OFFSET/FETCH: the
// ordered read goes into a ROWNUM-limited wrapper instead.
func (e *Exporter) legacyPageQuery(selectList, from string, quotedPKs, pkCols []string, pred string, offset int, where string) string {
	n := e.cfg.PageSize
	wherePart := ""
	if where != "" {
		wherePart = " WHERE " + where
	}

	if len(pkCols) == 0 {
		inner := fmt.Sprintf("SELECT %s FROM %s%s", selectList, from, wherePart)
		if offset <= 0 {
			return fmt.Sprintf("SELECT %s FROM (SELECT owl_pg__.*, ROWNUM AS owl_rn__ FROM (%s) owl_pg__ WHERE ROWNUM <= %d) WHERE owl_rn__ > 0",
				selectList, inner, n)
		}
		return fmt.Sprintf("SELECT %s FROM (SELECT owl_pg__.*, ROWNUM AS owl_rn__ FROM (%s) owl_pg__ WHERE ROWNUM <= %d) WHERE owl_rn__ > %d",
			selectList, inner, offset+n, offset)
	}

	orderBy := strings.Join(quotedPKs, ", ")
	inner := fmt.Sprintf("SELECT %s FROM %s%s ORDER BY %s", selectList, from, wherePart, orderBy)
	if pred != "" {
		cursorPart := pred
		if where != "" {
			cursorPart = where + " AND " + pred
		}
		inner = fmt.Sprintf("SELECT %s FROM %s WHERE %s ORDER BY %s", selectList, from, cursorPart, orderBy)
	}
	return fmt.Sprintf("SELECT %s FROM (%s) WHERE ROWNUM <= %d", selectList, inner, n)
}

func isBinaryType(typeName string) bool {
	// go-ora reports Oracle BLOB columns as "LongRaw"; without it the
	// exporter wrote raw bytes into CSV/SQL (and the importer then dropped
	// the row on the invalid hex). Keep this list aligned with what drivers
	// actually return, not just the catalog type names.
	//
	// A length suffix is ignored ("RAW(16)", "VARBINARY(32)"): the catalog
	// type stands in for a driver that names none (see columnTypeName), and
	// some catalogs spell the length into the type.
	up := strings.ToUpper(strings.TrimSpace(typeName))
	if i := strings.IndexByte(up, '('); i > 0 {
		up = up[:i]
	}
	switch up {
	case "BLOB", "OCIBLOBLOCATOR", "BYTEA", "RAW", "LONGRAW", "LONG RAW", "BINARY", "VARBINARY", "LONGVARBINARY":
		return true
	default:
		return false
	}
}

// quoteIdent quotes an identifier for SQL.
func (e *Exporter) quoteIdent(name string) string {
	if e.isMySQL() {
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// schemaIdent quotes the owner segment of a runtime query. Oracle-family
// metadata lookups resolve the configured schema through UPPER(:1), so a
// lowercase schema still finds its tables; the data queries must address the
// same uppercase owner or every table probe fails with ORA-00942. Table and
// column names are left alone — they come from the dictionary in stored case.
func (e *Exporter) schemaIdent(schema string) string {
	if e.isOracle() {
		schema = strings.ToUpper(schema)
	}
	return e.quoteIdent(schema)
}
