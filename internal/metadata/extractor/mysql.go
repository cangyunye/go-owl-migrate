package extractor

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
)

// MySQLMetadataQuerier implements MetadataQuerier for MySQL by delegating to
// the embedded/overridden "mysql" YAML metadata profile (single source of truth).
type MySQLMetadataQuerier struct{}

func (MySQLMetadataQuerier) Type() string { return "mysql" }

func (MySQLMetadataQuerier) yamlQuerier() (*YAMLQuerier, error) {
	p, err := ResolveProfile("mysql")
	if err != nil {
		return nil, err
	}
	return NewYAMLQuerier(p, nil, nil), nil
}

func (q MySQLMetadataQuerier) QueryTables(db *sql.DB, schema string) ([]*md.TableDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryTables(db, schema)
}

func (q MySQLMetadataQuerier) QueryColumns(db *sql.DB, schema string) ([]*md.ColumnDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryColumns(db, schema)
}

func (q MySQLMetadataQuerier) QueryPrimaryKeys(db *sql.DB, schema string) ([]*md.PrimaryKeyDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryPrimaryKeys(db, schema)
}

func (q MySQLMetadataQuerier) QueryIndexes(db *sql.DB, schema string) ([]*md.IndexDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryIndexes(db, schema)
}

func (q MySQLMetadataQuerier) QueryForeignKeys(db *sql.DB, schema string) ([]*md.ForeignKeyDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryForeignKeys(db, schema)
}

func (q MySQLMetadataQuerier) QueryViews(db *sql.DB, schema string) ([]*md.ViewDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryViews(db, schema)
}

func (q MySQLMetadataQuerier) QuerySequences(db *sql.DB, schema string) ([]*md.SequenceDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QuerySequences(db, schema)
}

func (q MySQLMetadataQuerier) QueryTriggers(db *sql.DB, schema string) ([]*md.TriggerDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryTriggers(db, schema)
}

func (q MySQLMetadataQuerier) QuerySynonyms(db *sql.DB, schema string) ([]*md.SynonymDef, error) {
	return nil, nil
}

func (q MySQLMetadataQuerier) QueryFunctions(db *sql.DB, schema string) ([]*md.FunctionDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryFunctions(db, schema)
}

func (q MySQLMetadataQuerier) QueryMViews(db *sql.DB, schema string) ([]*md.MViewDef, error) {
	return nil, nil
}

func (q MySQLMetadataQuerier) QueryPackages(db *sql.DB, schema string) ([]*md.PackageDef, error) {
	return nil, nil
}

func (q MySQLMetadataQuerier) QueryPackageBodies(db *sql.DB, schema string) ([]*md.PackageBodyDef, error) {
	return nil, nil
}

// OceanBaseMySQLQuerier delegates to the "oceanbase-mysql" YAML metadata
// profile (MySQL base + OceanBase __all_sequence_object sequences).
type OceanBaseMySQLQuerier struct{ MySQLMetadataQuerier }

func (OceanBaseMySQLQuerier) Type() string { return "oceanbase-mysql" }

func (OceanBaseMySQLQuerier) QuerySequences(db *sql.DB, schema string) ([]*md.SequenceDef, error) {
	p, err := ResolveProfile("oceanbase-mysql")
	if err != nil {
		return nil, err
	}
	return NewYAMLQuerier(p, nil, nil).QuerySequences(db, schema)
}

// obYesNo 把 OB 内部字典的 0/1 标志转成 YES/NO（order_flag/cycle_flag）。
func obYesNo(v string) string {
	if seqInt(v) != 0 {
		return "YES"
	}
	return "NO"
}

// ── MySQL partition enrichment hook ──

type mysqlPartition struct {
	name   string
	method string
	expr   string
	desc   string
}

// enrichMySQLPartitions reconstructs PARTITION BY definitions from
// information_schema.partitions (best-effort; subpartitions are not rebuilt).
func enrichMySQLPartitions(ctx context.Context, db *sql.DB, schema string, tables []*md.TableDef) {
	if len(tables) == 0 {
		return
	}
	byName := make(map[string]*md.TableDef, len(tables))
	for _, t := range tables {
		byName[t.TableName] = t
	}
	rows, err := db.QueryContext(ctx, `
		SELECT table_name, partition_name, partition_method,
		       COALESCE(partition_expression, ''), COALESCE(partition_description, '')
		FROM information_schema.partitions
		WHERE table_schema = ? AND partition_name IS NOT NULL
		ORDER BY table_name, partition_ordinal_position`, schema)
	if err != nil {
		return
	}
	defer rows.Close()

	grouped := make(map[string][]mysqlPartition)
	for rows.Next() {
		var tableName string
		var name, method, expr, descr sql.NullString
		if err := rows.Scan(&tableName, &name, &method, &expr, &descr); err != nil {
			return
		}
		grouped[tableName] = append(grouped[tableName], mysqlPartition{
			name: name.String, method: strings.ToUpper(method.String),
			expr: expr.String, desc: descr.String,
		})
	}

	for tableName, parts := range grouped {
		tbl, ok := byName[tableName]
		if !ok || len(parts) == 0 {
			continue
		}
		if info := buildMySQLPartitionClause(parts); info != "" {
			tbl.Partitioned = "YES"
			tbl.PartitionInfo = info
		}
	}
}

func buildMySQLPartitionClause(parts []mysqlPartition) string {
	method := parts[0].method
	expr := parts[0].expr
	switch method {
	case "HASH", "KEY", "LINEAR HASH", "LINEAR KEY":
		return fmt.Sprintf("PARTITION BY %s(%s) PARTITIONS %d", method, expr, len(parts))
	case "RANGE", "RANGE COLUMNS":
		return buildMySQLValuesPartitionList(method, expr, parts, "VALUES LESS THAN")
	case "LIST", "LIST COLUMNS":
		return buildMySQLValuesPartitionList(method, expr, parts, "VALUES IN")
	default:
		return ""
	}
}

func buildMySQLValuesPartitionList(method, expr string, parts []mysqlPartition, verb string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "PARTITION BY %s(%s) (\n", method, expr)
	for i, p := range parts {
		if i > 0 {
			b.WriteString(",\n")
		}
		fmt.Fprintf(&b, "  PARTITION %s %s (%s)", p.name, verb, p.desc)
	}
	b.WriteString("\n)")
	return b.String()
}
