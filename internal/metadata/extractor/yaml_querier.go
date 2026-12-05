package extractor

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor/profile"
)

// QueryTrace records one executed metadata query for observability (logs, CLI
// diagnostics, and Web dry-run inspection).
type QueryTrace struct {
	Object        string `json:"object"`
	Profile       string `json:"profile"`
	ProfileSource string `json:"profile_source,omitempty"`
	ExecutedSQL   string `json:"executed_sql"`
	FallbackIndex int    `json:"fallback_index"` // 0 = primary SQL, >=1 = fallback_sql[i-1]
	Binds         []any  `json:"binds,omitempty"`
	RowCount      int    `json:"row_count"`
	ElapsedMS     int64  `json:"elapsed_ms"`
	Status        string `json:"status"` // ok | fallback_ok | warn_empty | skipped | error
	Warning       string `json:"warning,omitempty"`
	Error         string `json:"error,omitempty"`
}

// ExtractTrace collects per-object QueryTrace entries for an extraction run.
type ExtractTrace struct {
	Profile       string       `json:"profile"`
	ProfileSource string       `json:"profile_source,omitempty"`
	Entries       []QueryTrace `json:"entries"`
}

func (t *ExtractTrace) add(e QueryTrace) {
	if t == nil {
		return
	}
	t.Entries = append(t.Entries, e)
}

// DryRunResult is returned by YAMLQuerier.DryRunObject for CLI/Web live
// metadata query observation and troubleshooting.
type DryRunResult struct {
	Object        string           `json:"object"`
	Profile       string           `json:"profile"`
	ProfileSource string           `json:"profile_source,omitempty"`
	ExecutedSQL   string           `json:"executed_sql"`
	FallbackIndex int              `json:"fallback_index"`
	Binds         []any            `json:"binds,omitempty"`
	ElapsedMS     int64            `json:"elapsed_ms"`
	Columns       []string         `json:"columns,omitempty"`
	RawRows       []map[string]any `json:"raw_rows,omitempty"`
	TotalFetched  int              `json:"total_fetched"`
	Truncated     bool             `json:"truncated,omitempty"`
	MappedIR      any              `json:"mapped_ir,omitempty"`
	Status        string           `json:"status"`
	Warning       string           `json:"warning,omitempty"`
	Error         string           `json:"error,omitempty"`
}

// YAMLQuerier executes metadata introspection queries driven by a resolved
// profile.Profile and maps result columns safely into canonical SchemaModel IR
// structs.
type YAMLQuerier struct {
	Profile *profile.Profile
	Logger  *zap.Logger
	Trace   *ExtractTrace
	// extractCtx is the caller's context injected by ExtractWithOptions, so
	// timeouts / Ctrl-C / Web request cancellation actually abort metadata
	// queries. Methods fall back to context.Background() when unset.
	extractCtx context.Context
}

// NewYAMLQuerier creates a MetadataQuerier backed by a resolved profile.
func NewYAMLQuerier(p *profile.Profile, log *zap.Logger, trace *ExtractTrace) *YAMLQuerier {
	return &YAMLQuerier{Profile: p, Logger: log, Trace: trace}
}

// setExtractCtx injects the caller's context; used via an optional interface
// by ExtractWithOptions so the concrete type stays behind the MetadataQuerier
// abstraction.
func (q *YAMLQuerier) setExtractCtx(ctx context.Context) { q.extractCtx = ctx }

// callCtx returns the extraction context or Background when none was injected.
func (q *YAMLQuerier) callCtx() context.Context {
	if q.extractCtx != nil {
		return q.extractCtx
	}
	return context.Background()
}

func (q *YAMLQuerier) Type() string {
	if q == nil || q.Profile == nil {
		return ""
	}
	return q.Profile.Name
}

func (q *YAMLQuerier) specFor(obj string) *profile.QuerySpec {
	if q == nil || q.Profile == nil || q.Profile.Queries == nil {
		return nil
	}
	s := q.Profile.Queries[profile.CanonicalObjectName(obj)]
	if s == nil || s.Disabled || strings.TrimSpace(s.SQL) == "" {
		return nil
	}
	return s
}

func (q *YAMLQuerier) buildBinds(spec *profile.QuerySpec, schema string) []any {
	if spec == nil {
		return nil
	}
	effSchema := schema
	if q.Profile != nil {
		switch q.Profile.SchemaCase {
		case "upper":
			effSchema = strings.ToUpper(schema)
		case "lower":
			effSchema = strings.ToLower(schema)
		}
	}
	if len(spec.Binds) == 0 {
		return nil
	}
	args := make([]any, 0, len(spec.Binds))
	for _, b := range spec.Binds {
		switch strings.ToLower(strings.TrimSpace(b)) {
		case "schema":
			args = append(args, effSchema)
		case "schema_upper":
			args = append(args, strings.ToUpper(schema))
		case "schema_lower":
			args = append(args, strings.ToLower(schema))
		default:
			args = append(args, b)
		}
	}
	return args
}

// queryRows runs spec.SQL (and spec.FallbackSQL on error), scans all rows into
// NULL-safe lowercase-keyed maps, logs debug diagnostics, and records a
// QueryTrace entry.
func (q *YAMLQuerier) queryRows(ctx context.Context, db *sql.DB, objName, schema string, spec *profile.QuerySpec, limit int) (cols []string, rowsOut []map[string]any, tr QueryTrace, truncated bool, retErr error) {
	profName := ""
	profSrc := ""
	if q.Profile != nil {
		profName = q.Profile.Name
		profSrc = q.Profile.Source
	}
	tr = QueryTrace{
		Object:        objName,
		Profile:       profName,
		ProfileSource: profSrc,
		Status:        "skipped",
	}
	if spec == nil || spec.Disabled || strings.TrimSpace(spec.SQL) == "" {
		q.Trace.add(tr)
		return nil, nil, tr, false, nil
	}

	// Special OceanBase version pre-gate for mviews: must run before querying
	// all_mviews so older OceanBase tenants (<4.3.3) never touch all_mviews.
	if spec.Enrich == "oracle_mviews_ob_guard" {
		oq := q.oracleHelper()
		if ver, ok := oq.queryVersion(q.callCtx(), db); ok && !ver.atLeast(4, 3, 3) {
			tr.Status = "skipped"
			tr.Warning = fmt.Sprintf("OceanBase version %d.%d.%d < 4.3.3, skipping all_mviews", ver.major, ver.minor, ver.patch)
			q.Trace.add(tr)
			return nil, nil, tr, false, nil
		}
	}

	candidates := make([]string, 0, 1+len(spec.FallbackSQL))
	candidates = append(candidates, strings.TrimSpace(spec.SQL))
	for _, fb := range spec.FallbackSQL {
		if t := strings.TrimSpace(fb); t != "" {
			candidates = append(candidates, t)
		}
	}

	args := q.buildBinds(spec, schema)
	tr.Binds = args
	start := time.Now()

	var lastErr error
	var lastSQL string
	for idx, sqlText := range candidates {
		lastSQL = sqlText
		callArgs := args
		// If a fallback SQL has fewer placeholders than the primary SQL, trim args safely.
		if pc := profile.PlaceholderCount(sqlText); pc >= 0 && pc < len(callArgs) {
			callArgs = callArgs[:pc]
		}
		tr.ExecutedSQL = sqlText
		tr.FallbackIndex = idx
		tr.Binds = callArgs

		if q.Logger != nil {
			q.Logger.Debug("extractor.query",
				zap.String("profile", profName),
				zap.String("source", profSrc),
				zap.String("object", objName),
				zap.Int("fallback_index", idx),
				zap.Any("binds", callArgs),
				zap.String("sql", compactSQL(sqlText)),
			)
		}

		c, r, trunc, err := runAndScanAll(ctx, db, sqlText, callArgs, limit)
		if err == nil {
			tr.ElapsedMS = time.Since(start).Milliseconds()
			tr.RowCount = len(r)
			if idx > 0 {
				tr.Status = "fallback_ok"
				if lastErr != nil {
					tr.Warning = fmt.Sprintf("primary query failed (%v); succeeded with fallback #%d", lastErr, idx)
				}
			} else {
				tr.Status = "ok"
			}
			if q.Logger != nil {
				q.Logger.Debug("extractor.query.done",
					zap.String("profile", profName),
					zap.String("object", objName),
					zap.String("status", tr.Status),
					zap.Int("rows", len(r)),
					zap.Int64("elapsed_ms", tr.ElapsedMS),
				)
			}
			q.Trace.add(tr)
			return c, r, tr, trunc, nil
		}

		lastErr = err
		if q.Logger != nil {
			q.Logger.Debug("extractor.query.error",
				zap.String("profile", profName),
				zap.String("object", objName),
				zap.Int("fallback_index", idx),
				zap.Error(err),
			)
		}
	}

	tr.ElapsedMS = time.Since(start).Milliseconds()

	// OceanBase mviews missing-view degradation (ORA-00942 degrades to empty,
	// while real transport errors propagate).
	if spec.Enrich == "oracle_mviews_ob_guard" && isMissingViewError(lastErr) {
		tr.Status = "warn_empty"
		tr.Warning = fmt.Sprintf("dictionary view unavailable (%v); degraded to empty", lastErr)
		q.Trace.add(tr)
		return nil, nil, tr, false, nil
	}

	policy := spec.EffectiveOnError(objName)
	switch policy {
	case "warn_empty", "skip":
		tr.Status = policy
		tr.Warning = lastErr.Error()
		if q.Logger != nil && policy == "warn_empty" {
			q.Logger.Warn("extractor.query.degraded",
				zap.String("profile", profName),
				zap.String("object", objName),
				zap.Error(lastErr),
				zap.String("sql", compactSQL(lastSQL)),
			)
		}
		q.Trace.add(tr)
		return nil, nil, tr, false, nil
	default:
		tr.Status = "error"
		tr.Error = lastErr.Error()
		q.Trace.add(tr)
		return nil, nil, tr, false, fmt.Errorf("[%s/%s] %w (SQL: %s)", profName, objName, lastErr, compactSQL(lastSQL))
	}
}

func runAndScanAll(ctx context.Context, db *sql.DB, sqlText string, args []any, limit int) (cols []string, out []map[string]any, truncated bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := db.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, nil, false, err
	}
	defer rows.Close()

	rawCols, err := rows.Columns()
	if err != nil {
		return nil, nil, false, err
	}
	lowerCols := make([]string, len(rawCols))
	for i, c := range rawCols {
		lowerCols[i] = strings.ToLower(strings.TrimSpace(c))
	}

	// Reusable scan buffers: allocating two []any per row inside the hot loop
	// multiplied GC pressure on large schemas (columns query alone can be
	// 100k+ rows). Values are consumed into the row map before the next Scan,
	// and normalizeScannedValue copies []byte to string, so reuse is safe.
	holders := make([]any, len(rawCols))
	ptrs := make([]any, len(rawCols))
	for i := range holders {
		ptrs[i] = &holders[i]
	}

	for rows.Next() {
		if limit > 0 && len(out) >= limit {
			truncated = true
			break
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, false, err
		}
		rowMap := make(map[string]any, len(rawCols))
		for i, key := range lowerCols {
			rowMap[key] = normalizeScannedValue(holders[i])
		}
		out = append(out, rowMap)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, err
	}
	return rawCols, out, truncated, nil
}

func normalizeScannedValue(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case []byte:
		return string(x)
	default:
		return x
	}
}

func compactSQL(s string) string {
	fields := strings.Fields(s)
	joined := strings.Join(fields, " ")
	if len(joined) > 360 {
		return joined[:360] + "..."
	}
	return joined
}

// ── Field extraction & transform helpers ──

func getMappedString(row map[string]any, mapping map[string]profile.FieldMap, field string, fallbackDefault string) string {
	fm, hasMap := mapping[field]
	if !hasMap {
		// Direct column-name fallback if user didn't list explicit mapping
		if raw, ok := row[field]; ok && raw != nil {
			return valueToString(raw)
		}
		return fallbackDefault
	}
	var val string
	found := false
	if fm.Col != "" {
		colKey := strings.ToLower(fm.Col)
		if raw, ok := row[colKey]; ok && raw != nil {
			val = valueToString(raw)
			found = true
		}
	}
	// A configured default is the final value, not transform input: a
	// transform such as non_empty_yes would otherwise turn the default
	// "NO" into "YES" whenever the column is absent or NULL. This is how
	// PostgreSQL identity columns ended up all being reported as YES.
	if !found || val == "" {
		if fm.Default != "" {
			return fm.Default
		}
		if !found {
			return fallbackDefault
		}
	}
	return applyTransform(val, fm.Transform)
}

func getMappedInt(row map[string]any, mapping map[string]profile.FieldMap, field string, fallbackDefault int) (int, bool) {
	fm, hasMap := mapping[field]
	var raw any
	var ok bool
	if hasMap {
		if fm.Col != "" {
			raw, ok = row[strings.ToLower(fm.Col)]
		}
	} else {
		raw, ok = row[field]
	}
	if !ok || raw == nil {
		if hasMap && fm.Default != "" {
			return parseIntSafe(fm.Default), true
		}
		return fallbackDefault, false
	}
	if hasMap && fm.Transform == "seq_int" {
		return seqInt(valueToString(raw)), true
	}
	switch x := raw.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case int32:
		return int(x), true
	case uint64:
		return int(x), true
	case float64:
		return int(x), true
	case float32:
		return int(x), true
	default:
		s := strings.TrimSpace(valueToString(raw))
		if s == "" {
			return fallbackDefault, false
		}
		return seqInt(s), true
	}
}

func valueToString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprint(x)
	}
}

func parseIntSafe(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return seqInt(s)
	}
	return n
}

func applyTransform(val, transform string) string {
	switch transform {
	case "":
		return val
	case "trim":
		return strings.TrimSpace(val)
	case "upper":
		return strings.ToUpper(val)
	case "lower":
		return strings.ToLower(val)
	case "yes_no":
		switch strings.ToUpper(strings.TrimSpace(val)) {
		case "Y", "YES", "1", "TRUE", "T":
			return "YES"
		default:
			return "NO"
		}
	case "oracle_nullable":
		if strings.EqualFold(strings.TrimSpace(val), "N") || strings.EqualFold(strings.TrimSpace(val), "NO") {
			return "NO"
		}
		return "YES"
	case "ob_yes_no":
		return obYesNo(val)
	case "non_empty_yes":
		if strings.TrimSpace(val) != "" {
			return "YES"
		}
		return "NO"
	case "seq_int":
		return strconv.Itoa(seqInt(val))
	default:
		return val
	}
}

func (q *YAMLQuerier) oracleHelper() OracleMetadataQuerier {
	ph := ""
	if q.Profile != nil && q.Profile.Placeholder == "?" {
		ph = "?"
	}
	isOB := q.Profile != nil && (q.Profile.Name == "oceanbase-oracle" || q.Profile.Name == "oceanbase-oracle-wire")
	return OracleMetadataQuerier{Placeholder: ph, OceanBase: isOB}
}

// ── MetadataQuerier implementation ──

func (q *YAMLQuerier) QuerySchemas(db *sql.DB) ([]string, error) {
	spec := q.specFor("schemas")
	if spec == nil {
		return nil, nil
	}
	_, rows, _, _, err := q.queryRows(q.callCtx(), db, "schemas", "", spec, 0)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, row := range rows {
		name := getMappedString(row, spec.Mapping, "name", "")
		if name != "" {
			out = append(out, name)
		}
	}
	return out, nil
}

func (q *YAMLQuerier) QueryTables(db *sql.DB, schema string) ([]*md.TableDef, error) {
	spec := q.specFor("tables")
	if spec == nil {
		return nil, nil
	}
	_, rows, _, _, err := q.queryRows(q.callCtx(), db, "tables", schema, spec, 0)
	if err != nil {
		return nil, err
	}
	tables, err := mapTableRows(rows, schema, spec.Mapping)
	if err != nil {
		return nil, err
	}
	switch spec.Enrich {
	case "mysql_partitions":
		enrichMySQLPartitions(q.callCtx(), db, schema, tables)
	case "oracle_partitions":
		enrichOraclePartitions(q.callCtx(), db, schema, tables, q.oracleHelper())
	case "pg_tables_enrich":
		enrichPGPartitions(q.callCtx(), db, schema, tables)
		enrichPGRowCounts(q.callCtx(), db, schema, tables)
	}
	return tables, nil
}

func (q *YAMLQuerier) QueryColumns(db *sql.DB, schema string) ([]*md.ColumnDef, error) {
	spec := q.specFor("columns")
	if spec == nil {
		return nil, nil
	}
	_, rows, _, _, err := q.queryRows(q.callCtx(), db, "columns", schema, spec, 0)
	if err != nil {
		return nil, err
	}
	cols, err := mapColumnRows(rows, schema, spec.Mapping, spec.Enrich == "mysql_column_extra")
	if err != nil {
		return nil, err
	}
	if spec.Enrich == "pg_identity_sequences" {
		enrichPGIdentitySequences(q.callCtx(), db, schema, cols)
	}
	return cols, nil
}

func (q *YAMLQuerier) QueryPrimaryKeys(db *sql.DB, schema string) ([]*md.PrimaryKeyDef, error) {
	spec := q.specFor("primary_keys")
	if spec == nil {
		return nil, nil
	}
	_, rows, _, _, err := q.queryRows(q.callCtx(), db, "primary_keys", schema, spec, 0)
	if err != nil {
		return nil, err
	}
	return mapPrimaryKeyRows(rows, schema, spec.Mapping), nil
}

func (q *YAMLQuerier) QueryIndexes(db *sql.DB, schema string) ([]*md.IndexDef, error) {
	spec := q.specFor("indexes")
	if spec == nil {
		return nil, nil
	}
	_, rows, _, _, err := q.queryRows(q.callCtx(), db, "indexes", schema, spec, 0)
	if err != nil {
		return nil, err
	}
	return mapIndexRows(rows, schema, spec.Mapping), nil
}

func (q *YAMLQuerier) QueryForeignKeys(db *sql.DB, schema string) ([]*md.ForeignKeyDef, error) {
	spec := q.specFor("foreign_keys")
	if spec == nil {
		return nil, nil
	}
	_, rows, _, _, err := q.queryRows(q.callCtx(), db, "foreign_keys", schema, spec, 0)
	if err != nil {
		return nil, err
	}
	return mapForeignKeyRows(rows, schema, spec.Mapping), nil
}

func (q *YAMLQuerier) QueryViews(db *sql.DB, schema string) ([]*md.ViewDef, error) {
	spec := q.specFor("views")
	if spec == nil {
		return nil, nil
	}
	_, rows, _, _, err := q.queryRows(q.callCtx(), db, "views", schema, spec, 0)
	if err != nil {
		return nil, err
	}
	return mapViewRows(rows, schema, spec.Mapping), nil
}

func (q *YAMLQuerier) QueryMViews(db *sql.DB, schema string) ([]*md.MViewDef, error) {
	spec := q.specFor("mviews")
	if spec == nil {
		return nil, nil
	}
	_, rows, _, _, err := q.queryRows(q.callCtx(), db, "mviews", schema, spec, 0)
	if err != nil {
		return nil, err
	}
	return mapMViewRows(rows, schema, spec.Mapping), nil
}

func (q *YAMLQuerier) QuerySequences(db *sql.DB, schema string) ([]*md.SequenceDef, error) {
	spec := q.specFor("sequences")
	if spec == nil {
		return nil, nil
	}
	_, rows, _, _, err := q.queryRows(q.callCtx(), db, "sequences", schema, spec, 0)
	if err != nil {
		return nil, err
	}
	return mapSequenceRows(rows, schema, spec.Mapping), nil
}

func (q *YAMLQuerier) QueryTriggers(db *sql.DB, schema string) ([]*md.TriggerDef, error) {
	spec := q.specFor("triggers")
	if spec == nil {
		return nil, nil
	}
	_, rows, _, _, err := q.queryRows(q.callCtx(), db, "triggers", schema, spec, 0)
	if err != nil {
		return nil, err
	}
	return mapTriggerRows(rows, schema, spec.Mapping), nil
}

func (q *YAMLQuerier) QuerySynonyms(db *sql.DB, schema string) ([]*md.SynonymDef, error) {
	spec := q.specFor("synonyms")
	if spec == nil {
		return nil, nil
	}
	_, rows, _, _, err := q.queryRows(q.callCtx(), db, "synonyms", schema, spec, 0)
	if err != nil {
		return nil, err
	}
	return mapSynonymRows(rows, schema, spec.Mapping), nil
}

func (q *YAMLQuerier) QueryFunctions(db *sql.DB, schema string) ([]*md.FunctionDef, error) {
	spec := q.specFor("functions")
	if spec == nil {
		return nil, nil
	}
	_, rows, _, _, err := q.queryRows(q.callCtx(), db, "functions", schema, spec, 0)
	if err != nil {
		return nil, err
	}
	funcs := mapFunctionRows(rows, schema, spec.Mapping)
	if spec.Enrich == "oracle_functions_ddl" {
		oq := q.oracleHelper()
		for _, fn := range funcs {
			ddl, derr := oracleObjectDDL(q.callCtx(), db, oq, fn.FunctionType, fn.FunctionName, schema)
			if derr == nil && strings.TrimSpace(ddl) != "" {
				fn.FunctionBody = strings.TrimSpace(ddl)
			} else if src, serr := oracleSourceText(q.callCtx(), db, oq, schema, fn.FunctionName, fn.FunctionType); serr == nil {
				fn.FunctionBody = src
			} else if spec.EffectiveOnError("functions") == "fail" {
				return nil, serr
			}
			if strings.EqualFold(fn.FunctionType, "FUNCTION") {
				fn.ReturnType = oracleFunctionReturnType(q.callCtx(), db, oq, schema, fn.FunctionName)
			}
		}
	}
	return funcs, nil
}

func (q *YAMLQuerier) QueryPackages(db *sql.DB, schema string) ([]*md.PackageDef, error) {
	spec := q.specFor("packages")
	if spec == nil {
		return nil, nil
	}
	_, rows, _, _, err := q.queryRows(q.callCtx(), db, "packages", schema, spec, 0)
	if err != nil {
		return nil, err
	}
	pkgs := mapPackageRows(rows, schema, spec.Mapping)
	if spec.Enrich == "oracle_packages_ddl" {
		oq := q.oracleHelper()
		for _, pkg := range pkgs {
			ddl, derr := oracleObjectDDL(q.callCtx(), db, oq, "PACKAGE", pkg.PackageName, schema)
			if derr != nil {
				ddl, derr = oracleSourceText(q.callCtx(), db, oq, schema, pkg.PackageName, "PACKAGE")
				if derr != nil {
					if spec.EffectiveOnError("packages") == "fail" {
						return nil, derr
					}
					continue
				}
			}
			pkg.PackageSpec = strings.TrimSpace(ddl)
		}
	}
	return pkgs, nil
}

func (q *YAMLQuerier) QueryPackageBodies(db *sql.DB, schema string) ([]*md.PackageBodyDef, error) {
	spec := q.specFor("package_bodies")
	if spec == nil {
		return nil, nil
	}
	_, rows, _, _, err := q.queryRows(q.callCtx(), db, "package_bodies", schema, spec, 0)
	if err != nil {
		return nil, err
	}
	bodies := mapPackageBodyRows(rows, schema, spec.Mapping)
	if spec.Enrich == "oracle_package_bodies_ddl" {
		oq := q.oracleHelper()
		for _, body := range bodies {
			ddl, derr := oracleObjectDDL(q.callCtx(), db, oq, "PACKAGE_BODY", body.PackageName, schema)
			if derr != nil {
				ddl, derr = oracleSourceText(q.callCtx(), db, oq, schema, body.PackageName, "PACKAGE BODY")
				if derr != nil {
					if spec.EffectiveOnError("package_bodies") == "fail" {
						return nil, derr
					}
					continue
				}
			}
			body.PackageBody = strings.TrimSpace(ddl)
		}
	}
	return bodies, nil
}

// DryRunObject executes a single metadata object query with an optional row
// limit and returns both the raw SQL columns/rows and the mapped canonical IR
// objects so operators can inspect and debug any database (e.g. GoldenDB).
func (q *YAMLQuerier) DryRunObject(ctx context.Context, db *sql.DB, objectType, schema string, limit int) *DryRunResult {
	obj := profile.CanonicalObjectName(objectType)
	res := &DryRunResult{
		Object: obj,
	}
	if q.Profile != nil {
		res.Profile = q.Profile.Name
		res.ProfileSource = q.Profile.Source
	}
	spec := q.specFor(obj)
	if spec == nil {
		res.Status = "skipped"
		res.Warning = fmt.Sprintf("profile %q does not define a query for %q", res.Profile, obj)
		return res
	}
	if limit <= 0 {
		limit = 20
	}
	cols, rawRows, tr, truncated, err := q.queryRows(ctx, db, obj, schema, spec, limit)
	res.ExecutedSQL = tr.ExecutedSQL
	res.FallbackIndex = tr.FallbackIndex
	res.Binds = tr.Binds
	res.ElapsedMS = tr.ElapsedMS
	res.Status = tr.Status
	res.Warning = tr.Warning
	res.Columns = cols
	res.RawRows = rawRows
	res.TotalFetched = len(rawRows)
	res.Truncated = truncated
	if err != nil {
		res.Status = "error"
		res.Error = err.Error()
		return res
	}
	if len(rawRows) == 0 {
		return res
	}

	var mapErr error
	switch obj {
	case "schemas":
		var names []string
		for _, r := range rawRows {
			if n := getMappedString(r, spec.Mapping, "name", ""); n != "" {
				names = append(names, n)
			}
		}
		res.MappedIR = names
	case "tables":
		res.MappedIR, mapErr = mapTableRows(rawRows, schema, spec.Mapping)
	case "columns":
		res.MappedIR, mapErr = mapColumnRows(rawRows, schema, spec.Mapping, spec.Enrich == "mysql_column_extra")
	case "primary_keys":
		res.MappedIR = mapPrimaryKeyRows(rawRows, schema, spec.Mapping)
	case "indexes":
		res.MappedIR = mapIndexRows(rawRows, schema, spec.Mapping)
	case "foreign_keys":
		res.MappedIR = mapForeignKeyRows(rawRows, schema, spec.Mapping)
	case "views":
		res.MappedIR = mapViewRows(rawRows, schema, spec.Mapping)
	case "mviews":
		res.MappedIR = mapMViewRows(rawRows, schema, spec.Mapping)
	case "sequences":
		res.MappedIR = mapSequenceRows(rawRows, schema, spec.Mapping)
	case "triggers":
		res.MappedIR = mapTriggerRows(rawRows, schema, spec.Mapping)
	case "synonyms":
		res.MappedIR = mapSynonymRows(rawRows, schema, spec.Mapping)
	case "functions":
		res.MappedIR = mapFunctionRows(rawRows, schema, spec.Mapping)
	case "packages":
		res.MappedIR = mapPackageRows(rawRows, schema, spec.Mapping)
	case "package_bodies":
		res.MappedIR = mapPackageBodyRows(rawRows, schema, spec.Mapping)
	}
	if mapErr != nil {
		res.Status = "error"
		res.Error = "IR mapping error: " + mapErr.Error()
	}
	return res
}

// ── Per-object canonical IR mappers ──

func mapTableRows(rows []map[string]any, schema string, m map[string]profile.FieldMap) ([]*md.TableDef, error) {
	tables := make([]*md.TableDef, 0, len(rows))
	for _, row := range rows {
		tblSchema := getMappedString(row, m, "table_schema", schema)
		if tblSchema == "" {
			tblSchema = schema
		}
		tblName := getMappedString(row, m, "table_name", "")
		tbl, err := md.NewTableDef(tblSchema, tblName)
		if err != nil {
			return nil, err
		}
		tbl.TableType = getMappedString(row, m, "table_type", "TABLE")
		tbl.Engine = getMappedString(row, m, "engine", "")
		tbl.Tablespace = getMappedString(row, m, "tablespace", "")
		tbl.TableComment = getMappedString(row, m, "table_comment", "")
		tbl.Partitioned = getMappedString(row, m, "partitioned", "NO")
		tbl.PartitionInfo = getMappedString(row, m, "partition_info", "")
		tbl.RowFormat = getMappedString(row, m, "row_format", "")
		tbl.Temporary = getMappedString(row, m, "temporary", "")
		if rc, ok := getMappedInt(row, m, "row_count", 0); ok && rc > 0 {
			tbl.RowCount = rc
		}
		tbl.Charset = getMappedString(row, m, "charset", "")
		tbl.Collation = getMappedString(row, m, "collation", "")
		tbl.Owner = getMappedString(row, m, "owner", tblSchema)
		tables = append(tables, tbl)
	}
	return tables, nil
}

func mapColumnRows(rows []map[string]any, schema string, m map[string]profile.FieldMap, mysqlExtra bool) ([]*md.ColumnDef, error) {
	cols := make([]*md.ColumnDef, 0, len(rows))
	curTable := ""
	pos := 0
	for _, row := range rows {
		tblSchema := getMappedString(row, m, "table_schema", schema)
		if tblSchema == "" {
			tblSchema = schema
		}
		tblName := getMappedString(row, m, "table_name", "")
		colName := getMappedString(row, m, "column_name", "")
		dataType := getMappedString(row, m, "data_type", "")

		if tblName != curTable {
			curTable = tblName
			pos = 0
		}
		pos++
		ord, ok := getMappedInt(row, m, "ordinal_position", pos)
		if !ok || ord < 1 {
			ord = pos
		}

		col, err := md.NewColumnDef(tblSchema, tblName, colName, ord, dataType)
		if err != nil {
			return nil, err
		}
		col.DataLength, _ = getMappedInt(row, m, "data_length", 0)
		col.DataPrecision, _ = getMappedInt(row, m, "data_precision", 0)
		col.DataScale, _ = getMappedInt(row, m, "data_scale", 0)
		col.Nullable = getMappedString(row, m, "nullable", "YES")
		col.DefaultValue = getMappedString(row, m, "default_value", "")
		col.ColumnComment = getMappedString(row, m, "column_comment", "")
		col.CharUsed = getMappedString(row, m, "char_used", "")
		col.HiddenColumn = getMappedString(row, m, "hidden_column", "")
		col.VirtualExpression = getMappedString(row, m, "virtual_expression", "")
		col.EnumValues = getMappedString(row, m, "enum_values", "")
		col.CharacterSet = getMappedString(row, m, "character_set", "")
		col.Collation = getMappedString(row, m, "collation", "")
		col.OnUpdate = getMappedString(row, m, "on_update", "")

		col.IsIdentity = getMappedString(row, m, "is_identity", "NO")
		col.IdentityGeneration = getMappedString(row, m, "identity_generation", "")
		col.IdentityStart, _ = getMappedInt(row, m, "identity_start", 0)
		col.IdentityIncrement, _ = getMappedInt(row, m, "identity_increment", 0)
		if col.IsIdentity == "YES" && col.IdentityGeneration == "" {
			col.IdentityGeneration = "ALWAYS"
		}

		if mysqlExtra {
			extra := getMappedString(row, m, "extra", "")
			if strings.Contains(strings.ToLower(extra), "auto_increment") {
				col.IsIdentity = "YES"
				col.IdentityGeneration = "BY DEFAULT"
			}
			if idx := strings.Index(strings.ToLower(extra), "on update "); idx >= 0 {
				col.OnUpdate = strings.TrimSpace(extra[idx+len("on update "):])
			}
			colTypeRaw := getMappedString(row, m, "column_type_raw", "")
			if strings.HasPrefix(strings.ToLower(colTypeRaw), "enum(") {
				col.EnumValues = colTypeRaw
			}
		}

		cols = append(cols, col)
	}
	return cols, nil
}

func mapPrimaryKeyRows(rows []map[string]any, schema string, m map[string]profile.FieldMap) []*md.PrimaryKeyDef {
	out := make([]*md.PrimaryKeyDef, 0, len(rows))
	for i, row := range rows {
		tblSchema := getMappedString(row, m, "table_schema", schema)
		if tblSchema == "" {
			tblSchema = schema
		}
		ord, ok := getMappedInt(row, m, "ordinal_position", i+1)
		if !ok || ord < 1 {
			ord = i + 1
		}
		out = append(out, &md.PrimaryKeyDef{
			TableSchema:     tblSchema,
			TableName:       getMappedString(row, m, "table_name", ""),
			ConstraintName:  getMappedString(row, m, "constraint_name", "PRIMARY"),
			ColumnName:      getMappedString(row, m, "column_name", ""),
			OrdinalPosition: ord,
		})
	}
	return out
}

func mapIndexRows(rows []map[string]any, schema string, m map[string]profile.FieldMap) []*md.IndexDef {
	out := make([]*md.IndexDef, 0, len(rows))
	for i, row := range rows {
		tblSchema := getMappedString(row, m, "table_schema", schema)
		if tblSchema == "" {
			tblSchema = schema
		}
		colName := getMappedString(row, m, "column_name", "")
		expr := getMappedString(row, m, "expression", "")
		if colName == "" && expr == "" {
			continue
		}
		ord, ok := getMappedInt(row, m, "ordinal_position", i+1)
		if !ok {
			ord = i + 1
		}
		out = append(out, &md.IndexDef{
			TableSchema:     tblSchema,
			TableName:       getMappedString(row, m, "table_name", ""),
			IndexName:       getMappedString(row, m, "index_name", ""),
			IndexType:       getMappedString(row, m, "index_type", "BTREE"),
			Uniqueness:      getMappedString(row, m, "uniqueness", "NONUNIQUE"),
			ColumnName:      colName,
			OrdinalPosition: ord,
			Expression:      expr,
			Descend:         getMappedString(row, m, "descend", ""),
			WhereClause:     getMappedString(row, m, "where_clause", ""),
		})
	}
	return out
}

func mapForeignKeyRows(rows []map[string]any, schema string, m map[string]profile.FieldMap) []*md.ForeignKeyDef {
	out := make([]*md.ForeignKeyDef, 0, len(rows))
	for _, row := range rows {
		tblSchema := getMappedString(row, m, "table_schema", schema)
		if tblSchema == "" {
			tblSchema = schema
		}
		out = append(out, &md.ForeignKeyDef{
			ConstraintName: getMappedString(row, m, "constraint_name", ""),
			TableSchema:    tblSchema,
			TableName:      getMappedString(row, m, "table_name", ""),
			ColumnName:     getMappedString(row, m, "column_name", ""),
			RefSchema:      getMappedString(row, m, "ref_schema", tblSchema),
			RefTable:       getMappedString(row, m, "ref_table", ""),
			RefColumn:      getMappedString(row, m, "ref_column", ""),
			DeleteRule:     getMappedString(row, m, "delete_rule", ""),
			UpdateRule:     getMappedString(row, m, "update_rule", ""),
			Deferrable:     getMappedString(row, m, "deferrable", ""),
		})
	}
	return out
}

func mapViewRows(rows []map[string]any, schema string, m map[string]profile.FieldMap) []*md.ViewDef {
	out := make([]*md.ViewDef, 0, len(rows))
	for _, row := range rows {
		vSchema := getMappedString(row, m, "view_schema", schema)
		if vSchema == "" {
			vSchema = schema
		}
		out = append(out, &md.ViewDef{
			ViewSchema:     vSchema,
			ViewName:       getMappedString(row, m, "view_name", ""),
			ViewDefinition: getMappedString(row, m, "view_definition", ""),
			ViewComment:    getMappedString(row, m, "view_comment", ""),
			IsUpdatable:    getMappedString(row, m, "is_updatable", "NO"),
			CheckOption:    getMappedString(row, m, "check_option", ""),
			Owner:          getMappedString(row, m, "owner", vSchema),
		})
	}
	return out
}

func mapMViewRows(rows []map[string]any, schema string, m map[string]profile.FieldMap) []*md.MViewDef {
	out := make([]*md.MViewDef, 0, len(rows))
	for _, row := range rows {
		mvSchema := getMappedString(row, m, "mview_schema", schema)
		if mvSchema == "" {
			mvSchema = schema
		}
		out = append(out, &md.MViewDef{
			MViewSchema:     mvSchema,
			MViewName:       getMappedString(row, m, "mview_name", ""),
			MViewQuery:      getMappedString(row, m, "mview_query", ""),
			RefreshMethod:   getMappedString(row, m, "refresh_method", ""),
			RefreshMode:     getMappedString(row, m, "refresh_mode", ""),
			RefreshInterval: getMappedString(row, m, "refresh_interval", ""),
			BuildMode:       getMappedString(row, m, "build_mode", ""),
			MViewComment:    getMappedString(row, m, "mview_comment", ""),
		})
	}
	return out
}

func mapSequenceRows(rows []map[string]any, schema string, m map[string]profile.FieldMap) []*md.SequenceDef {
	out := make([]*md.SequenceDef, 0, len(rows))
	for _, row := range rows {
		sSchema := getMappedString(row, m, "sequence_schema", schema)
		if sSchema == "" {
			sSchema = schema
		}
		startVal, hasStart := getMappedInt(row, m, "start_value", 0)
		incr, _ := getMappedInt(row, m, "increment_by", 1)
		minVal, _ := getMappedInt(row, m, "min_value", 0)
		maxVal, _ := getMappedInt(row, m, "max_value", 0)
		cache, _ := getMappedInt(row, m, "cache_size", 0)
		curVal, _ := getMappedInt(row, m, "current_value", 0)
		if !hasStart {
			// Oracle exposes no original START WITH; resume from last_number / min_value.
			startVal = curVal
			if startVal <= 0 {
				startVal = minVal
			}
			if startVal < 1 {
				startVal = 1
			}
		}
		out = append(out, &md.SequenceDef{
			SequenceSchema: sSchema,
			SequenceName:   getMappedString(row, m, "sequence_name", ""),
			StartValue:     startVal,
			IncrementBy:    incr,
			MinValue:       minVal,
			MaxValue:       maxVal,
			Cycle:          getMappedString(row, m, "cycle", "NO"),
			CacheSize:      cache,
			OrderFlag:      getMappedString(row, m, "order_flag", "NO"),
			CurrentValue:   curVal,
			DataType:       getMappedString(row, m, "data_type", ""),
		})
	}
	return out
}

func mapTriggerRows(rows []map[string]any, schema string, m map[string]profile.FieldMap) []*md.TriggerDef {
	out := make([]*md.TriggerDef, 0, len(rows))
	for _, row := range rows {
		tSchema := getMappedString(row, m, "trigger_schema", schema)
		if tSchema == "" {
			tSchema = schema
		}
		tblSchema := getMappedString(row, m, "table_schema", schema)
		if tblSchema == "" {
			tblSchema = schema
		}
		out = append(out, &md.TriggerDef{
			TriggerSchema: tSchema,
			TriggerName:   getMappedString(row, m, "trigger_name", ""),
			TableSchema:   tblSchema,
			TableName:     getMappedString(row, m, "table_name", ""),
			TriggerType:   getMappedString(row, m, "trigger_type", ""),
			TriggerEvent:  getMappedString(row, m, "trigger_event", ""),
			TriggerBody:   getMappedString(row, m, "trigger_body", ""),
			Status:        getMappedString(row, m, "status", "ENABLED"),
			ForEach:       getMappedString(row, m, "for_each", "ROW"),
			WhenClause:    getMappedString(row, m, "when_clause", ""),
			Referencing:   getMappedString(row, m, "referencing", ""),
			Description:   getMappedString(row, m, "description", ""),
			Language:      getMappedString(row, m, "language", ""),
		})
	}
	return out
}

func mapSynonymRows(rows []map[string]any, schema string, m map[string]profile.FieldMap) []*md.SynonymDef {
	out := make([]*md.SynonymDef, 0, len(rows))
	for _, row := range rows {
		out = append(out, &md.SynonymDef{
			SynonymName:   getMappedString(row, m, "synonym_name", ""),
			SynonymSchema: getMappedString(row, m, "synonym_schema", schema),
			TargetSchema:  getMappedString(row, m, "target_schema", schema),
			TargetName:    getMappedString(row, m, "target_name", ""),
			IsPublic:      getMappedString(row, m, "is_public", "NO"),
			TargetType:    getMappedString(row, m, "target_type", ""),
		})
	}
	return out
}

func mapFunctionRows(rows []map[string]any, schema string, m map[string]profile.FieldMap) []*md.FunctionDef {
	out := make([]*md.FunctionDef, 0, len(rows))
	for _, row := range rows {
		fSchema := getMappedString(row, m, "function_schema", schema)
		if fSchema == "" {
			fSchema = schema
		}
		out = append(out, &md.FunctionDef{
			FunctionSchema: fSchema,
			FunctionName:   getMappedString(row, m, "function_name", ""),
			FunctionType:   getMappedString(row, m, "function_type", "FUNCTION"),
			ReturnType:     getMappedString(row, m, "return_type", ""),
			FunctionBody:   getMappedString(row, m, "function_body", ""),
			Language:       getMappedString(row, m, "language", ""),
			Status:         getMappedString(row, m, "status", "ENABLED"),
			Arguments:      getMappedString(row, m, "arguments", ""),
			AuthID:         getMappedString(row, m, "auth_id", ""),
			Deterministic:  getMappedString(row, m, "deterministic", ""),
			Parallel:       getMappedString(row, m, "parallel", ""),
		})
	}
	return out
}

func mapPackageRows(rows []map[string]any, schema string, m map[string]profile.FieldMap) []*md.PackageDef {
	out := make([]*md.PackageDef, 0, len(rows))
	for _, row := range rows {
		pSchema := getMappedString(row, m, "package_schema", schema)
		if pSchema == "" {
			pSchema = schema
		}
		out = append(out, &md.PackageDef{
			PackageSchema: pSchema,
			PackageName:   getMappedString(row, m, "package_name", ""),
			PackageSpec:   getMappedString(row, m, "package_spec", ""),
			Status:        getMappedString(row, m, "status", "ENABLED"),
			AuthID:        getMappedString(row, m, "auth_id", ""),
			Description:   getMappedString(row, m, "description", ""),
		})
	}
	return out
}

func mapPackageBodyRows(rows []map[string]any, schema string, m map[string]profile.FieldMap) []*md.PackageBodyDef {
	out := make([]*md.PackageBodyDef, 0, len(rows))
	for _, row := range rows {
		pSchema := getMappedString(row, m, "package_schema", schema)
		if pSchema == "" {
			pSchema = schema
		}
		out = append(out, &md.PackageBodyDef{
			PackageSchema: pSchema,
			PackageName:   getMappedString(row, m, "package_name", ""),
			PackageBody:   getMappedString(row, m, "package_body", ""),
			Status:        getMappedString(row, m, "status", "ENABLED"),
		})
	}
	return out
}
