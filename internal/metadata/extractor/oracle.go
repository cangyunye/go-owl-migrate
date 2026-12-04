package extractor

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor/profile"
)

// OracleMetadataQuerier implements MetadataQuerier for Oracle by delegating to
// the corresponding embedded/overridden YAML metadata profile ("oracle",
// "oceanbase-oracle", or "oceanbase-oracle-wire").
type OracleMetadataQuerier struct {
	Placeholder string
	OceanBase   bool
}

func (OracleMetadataQuerier) Type() string { return "oracle" }

func (q OracleMetadataQuerier) yamlQuerier() (*YAMLQuerier, error) {
	profName := "oracle"
	if q.OceanBase && q.Placeholder == "?" {
		profName = "oceanbase-oracle-wire"
	} else if q.OceanBase {
		profName = "oceanbase-oracle"
	}
	p, err := ResolveProfile(profName)
	if err != nil {
		return nil, err
	}
	if q.Placeholder == "?" && p.Placeholder != "?" {
		cp := p.Clone()
		cp.Placeholder = "?"
		for _, qs := range cp.Queries {
			if qs == nil {
				continue
			}
			qs.SQL = profile.RewritePlaceholders(qs.SQL, "?")
			for i, fb := range qs.FallbackSQL {
				qs.FallbackSQL[i] = profile.RewritePlaceholders(fb, "?")
			}
		}
		p = cp
	}
	return NewYAMLQuerier(p, nil, nil), nil
}

var oracleBindRe = regexp.MustCompile(`:\d+`)

func (q OracleMetadataQuerier) bind(sqlText string) string {
	if q.Placeholder != "?" {
		return sqlText
	}
	return oracleBindRe.ReplaceAllString(sqlText, "?")
}

// isMissingViewError reports whether err is an ORA-00942 ("table or view does
// not exist"), which OceanBase Oracle tenants also surface as error code 942
// (SQLSTATE 42S02) over the MySQL wire protocol.
func isMissingViewError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToUpper(err.Error())
	return strings.Contains(msg, "ORA-00942") ||
		strings.Contains(msg, "DOES NOT EXIST") ||
		strings.Contains(msg, "ERROR 942")
}

// oracleVersion is a parsed X.Y.Z database version.
type oracleVersion struct{ major, minor, patch int }

var oracleVersionRe = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// parseOracleVersion extracts the first X.Y.Z from a version banner string
// (e.g. "OceanBase 4.3.3.0 (r100000192024040922)" -> 4.3.3, "Oracle Database
// 19c ... Release 19.0.0.0.0" -> 19.0.0).
func parseOracleVersion(banner string) (oracleVersion, bool) {
	m := oracleVersionRe.FindStringSubmatch(banner)
	if m == nil {
		return oracleVersion{}, false
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	patch, _ := strconv.Atoi(m[3])
	return oracleVersion{major, minor, patch}, true
}

// atLeast reports whether v >= the given (major, minor, patch).
func (v oracleVersion) atLeast(major, minor, patch int) bool {
	return v.major > major ||
		(v.major == major && (v.minor > minor || (v.minor == minor && v.patch >= patch)))
}

// queryVersion reads the first banner line from v$version (available in both
// native Oracle and OceanBase Oracle-compatible tenants) and parses it.
func (q OracleMetadataQuerier) queryVersion(ctx context.Context, db *sql.DB) (oracleVersion, bool) {
	rows, err := db.QueryContext(ctx, "SELECT banner FROM v$version WHERE ROWNUM = 1")
	if err != nil {
		return oracleVersion{}, false
	}
	defer rows.Close()
	var banner string
	if !rows.Next() || rows.Scan(&banner) != nil {
		return oracleVersion{}, false
	}
	return parseOracleVersion(banner)
}

func (q OracleMetadataQuerier) QueryTables(db *sql.DB, schema string) ([]*md.TableDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryTables(db, schema)
}

func (q OracleMetadataQuerier) QueryColumns(db *sql.DB, schema string) ([]*md.ColumnDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryColumns(db, schema)
}

func (q OracleMetadataQuerier) QueryPrimaryKeys(db *sql.DB, schema string) ([]*md.PrimaryKeyDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryPrimaryKeys(db, schema)
}

func (q OracleMetadataQuerier) QueryIndexes(db *sql.DB, schema string) ([]*md.IndexDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryIndexes(db, schema)
}

func (q OracleMetadataQuerier) QueryForeignKeys(db *sql.DB, schema string) ([]*md.ForeignKeyDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryForeignKeys(db, schema)
}

func (q OracleMetadataQuerier) QueryViews(db *sql.DB, schema string) ([]*md.ViewDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryViews(db, schema)
}

func (q OracleMetadataQuerier) QuerySequences(db *sql.DB, schema string) ([]*md.SequenceDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QuerySequences(db, schema)
}

func (q OracleMetadataQuerier) QueryTriggers(db *sql.DB, schema string) ([]*md.TriggerDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryTriggers(db, schema)
}

func (q OracleMetadataQuerier) QuerySynonyms(db *sql.DB, schema string) ([]*md.SynonymDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QuerySynonyms(db, schema)
}

func (q OracleMetadataQuerier) QueryFunctions(db *sql.DB, schema string) ([]*md.FunctionDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryFunctions(db, schema)
}

func (q OracleMetadataQuerier) QueryMViews(db *sql.DB, schema string) ([]*md.MViewDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryMViews(db, schema)
}

func (q OracleMetadataQuerier) QueryPackages(db *sql.DB, schema string) ([]*md.PackageDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryPackages(db, schema)
}

func (q OracleMetadataQuerier) QueryPackageBodies(db *sql.DB, schema string) ([]*md.PackageBodyDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryPackageBodies(db, schema)
}

// OceanBaseOracleWireQuerier extracts Oracle-compatible metadata from an
// OceanBase Oracle tenant reached over the MySQL wire protocol, which uses
// "?" placeholders instead of ":N".
type OceanBaseOracleWireQuerier struct{ OracleMetadataQuerier }

func (OceanBaseOracleWireQuerier) Type() string { return "oceanbase-oracle-wire" }

// DamengQuerier extracts metadata from DM (达梦) / TimesTen via the "dameng"
// YAML profile (narrow Oracle dictionary + warn_empty on peripheral objects).
type DamengQuerier struct{ OracleMetadataQuerier }

func (DamengQuerier) Type() string { return "dameng" }

func (DamengQuerier) yamlQuerier() (*YAMLQuerier, error) {
	p, err := ResolveProfile("dameng")
	if err != nil {
		return nil, err
	}
	return NewYAMLQuerier(p, nil, nil), nil
}

func (q DamengQuerier) QueryViews(db *sql.DB, schema string) ([]*md.ViewDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryViews(db, schema)
}

func (q DamengQuerier) QuerySequences(db *sql.DB, schema string) ([]*md.SequenceDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QuerySequences(db, schema)
}

func (q DamengQuerier) QueryTriggers(db *sql.DB, schema string) ([]*md.TriggerDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryTriggers(db, schema)
}

func (q DamengQuerier) QuerySynonyms(db *sql.DB, schema string) ([]*md.SynonymDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QuerySynonyms(db, schema)
}

func (q DamengQuerier) QueryFunctions(db *sql.DB, schema string) ([]*md.FunctionDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryFunctions(db, schema)
}

func (q DamengQuerier) QueryMViews(db *sql.DB, schema string) ([]*md.MViewDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryMViews(db, schema)
}

func (q DamengQuerier) QueryPackages(db *sql.DB, schema string) ([]*md.PackageDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryPackages(db, schema)
}

func (q DamengQuerier) QueryPackageBodies(db *sql.DB, schema string) ([]*md.PackageBodyDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryPackageBodies(db, schema)
}

// ── Oracle enrichment / post-processing hooks ──

// enrichOraclePartitions reconstructs PARTITION BY definitions (best-effort:
// INTERVAL clauses and subpartitions are not rebuilt).
func enrichOraclePartitions(ctx context.Context, db *sql.DB, schema string, tables []*md.TableDef, q OracleMetadataQuerier) {
	if len(tables) == 0 {
		return
	}
	byName := make(map[string]*md.TableDef, len(tables))
	for _, t := range tables {
		byName[t.TableName] = t
	}

	rows, err := db.QueryContext(ctx, q.bind(`
		SELECT pt.table_name, pt.partitioning_type, pt.partition_count,
			LISTAGG(kc.column_name, ', ') WITHIN GROUP (ORDER BY kc.column_position) AS key_cols
		FROM all_part_tables pt
		LEFT JOIN all_part_key_columns kc
			ON kc.owner = pt.owner AND kc.name = pt.table_name AND kc.object_type = 'TABLE'
		WHERE pt.owner = UPPER(:1)
		GROUP BY pt.table_name, pt.partitioning_type, pt.partition_count`), schema)
	if err != nil {
		return
	}
	type partMeta struct {
		pType   string
		count   int
		keyCols string
	}
	metas := make(map[string]partMeta)
	for rows.Next() {
		var tableName, pType string
		var count int
		var keyCols sql.NullString
		if err := rows.Scan(&tableName, &pType, &count, &keyCols); err != nil {
			rows.Close()
			return
		}
		metas[tableName] = partMeta{pType: strings.ToUpper(pType), count: count, keyCols: keyCols.String}
	}
	rows.Close()

	for tableName, meta := range metas {
		tbl, ok := byName[tableName]
		if !ok {
			continue
		}
		tbl.Partitioned = "YES"
		tbl.PartitionInfo = buildOraclePartitionClause(ctx, db, schema, q, tableName, meta.pType, meta.count, meta.keyCols)
	}
}

func buildOraclePartitionClause(ctx context.Context, db *sql.DB, schema string, q OracleMetadataQuerier, table, pType string, count int, keyCols string) string {
	switch pType {
	case "HASH", "SYSTEM":
		if keyCols == "" {
			keyCols = "/* key column unknown */"
		}
		return fmt.Sprintf("PARTITION BY %s(%s) PARTITIONS %d", pType, keyCols, count)
	case "RANGE", "LIST":
		verb := "VALUES LESS THAN"
		if pType == "LIST" {
			verb = "VALUES"
		}
		rows, err := db.QueryContext(ctx, q.bind(`
			SELECT partition_name, high_value
			FROM all_tab_partitions
			WHERE table_owner = UPPER(:1) AND table_name = :2
			ORDER BY partition_position`), schema, table)
		if err != nil {
			return fmt.Sprintf("PARTITION BY %s(%s) PARTITIONS %d", pType, keyCols, count)
		}
		defer rows.Close()
		var b strings.Builder
		fmt.Fprintf(&b, "PARTITION BY %s(%s) (\n", pType, keyCols)
		first := true
		for rows.Next() {
			var partName string
			var highValue sql.NullString
			if err := rows.Scan(&partName, &highValue); err != nil {
				return fmt.Sprintf("PARTITION BY %s(%s) PARTITIONS %d", pType, keyCols, count)
			}
			if !first {
				b.WriteString(",\n")
			}
			first = false
			fmt.Fprintf(&b, "  PARTITION %s %s (%s)", partName, verb, highValue.String)
		}
		b.WriteString("\n)")
		return b.String()
	default:
		return ""
	}
}

// seqInt 把字典返回的数值解析为 int。OB/Oracle 的 all_sequences 默认
// MAX_VALUE 为 10^28-1（驱动以 string 返回，超出 int64）：解析失败记 0，
// 语义为"无上限/未知"，生成侧遇 0 不输出 MAXVALUE 子句。
func seqInt(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err == nil {
		return int(n)
	}
	// 驱动可能以浮点形式给出大数（go-ora 对 NUMBER 的默认转换）
	if f, ferr := strconv.ParseFloat(s, 64); ferr == nil && f > 0 && f < 9.2e18 {
		return int(f)
	}
	return 0
}

// oracleObjectDDL fetches full DDL via DBMS_METADATA (comments included).
func oracleObjectDDL(ctx context.Context, db *sql.DB, q OracleMetadataQuerier, objectType, name, schema string) (string, error) {
	var ddl string
	err := db.QueryRowContext(ctx, q.bind(`SELECT DBMS_METADATA.GET_DDL(:1, :2, :3) FROM DUAL`),
		objectType, name, strings.ToUpper(schema)).Scan(&ddl)
	if err != nil {
		return "", err
	}
	return ddl, nil
}

// oracleSourceText aggregates all_source lines for one object.
func oracleSourceText(ctx context.Context, db *sql.DB, q OracleMetadataQuerier, schema, name, objectType string) (string, error) {
	rows, err := db.QueryContext(ctx, q.bind(`
		SELECT text
		FROM all_source
		WHERE owner = UPPER(:1) AND name = :2 AND UPPER(type) = UPPER(:3)
		ORDER BY line`), schema, name, objectType)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return "", err
		}
		b.WriteString(line)
	}
	return b.String(), rows.Err()
}

func oracleFunctionReturnType(ctx context.Context, db *sql.DB, q OracleMetadataQuerier, schema, name string) string {
	var dataType string
	err := db.QueryRowContext(ctx, q.bind(`
		SELECT data_type
		FROM all_arguments
		WHERE owner = UPPER(:1) AND object_name = :2 AND position = 0 AND data_level = 0`),
		schema, name).Scan(&dataType)
	if err != nil {
		return ""
	}
	return dataType
}
