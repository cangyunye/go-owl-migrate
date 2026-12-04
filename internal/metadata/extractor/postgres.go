package extractor

import (
	"context"
	"database/sql"
	"strings"

	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
)

// PGMetadataQuerier implements MetadataQuerier for PostgreSQL / openGauss /
// PanWeiDB by delegating to the "postgres" YAML metadata profile.
type PGMetadataQuerier struct{}

func (PGMetadataQuerier) Type() string { return "postgres" }

func (PGMetadataQuerier) yamlQuerier() (*YAMLQuerier, error) {
	p, err := ResolveProfile("postgres")
	if err != nil {
		return nil, err
	}
	return NewYAMLQuerier(p, nil, nil), nil
}

func (q PGMetadataQuerier) QueryTables(db *sql.DB, schema string) ([]*md.TableDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryTables(db, schema)
}

func (q PGMetadataQuerier) QueryColumns(db *sql.DB, schema string) ([]*md.ColumnDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryColumns(db, schema)
}

func (q PGMetadataQuerier) QueryPrimaryKeys(db *sql.DB, schema string) ([]*md.PrimaryKeyDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryPrimaryKeys(db, schema)
}

func (q PGMetadataQuerier) QueryIndexes(db *sql.DB, schema string) ([]*md.IndexDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryIndexes(db, schema)
}

func (q PGMetadataQuerier) QueryForeignKeys(db *sql.DB, schema string) ([]*md.ForeignKeyDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryForeignKeys(db, schema)
}

func (q PGMetadataQuerier) QueryViews(db *sql.DB, schema string) ([]*md.ViewDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryViews(db, schema)
}

func (q PGMetadataQuerier) QuerySequences(db *sql.DB, schema string) ([]*md.SequenceDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QuerySequences(db, schema)
}

func (q PGMetadataQuerier) QueryTriggers(db *sql.DB, schema string) ([]*md.TriggerDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryTriggers(db, schema)
}

func (q PGMetadataQuerier) QuerySynonyms(db *sql.DB, schema string) ([]*md.SynonymDef, error) {
	return nil, nil
}

func (q PGMetadataQuerier) QueryFunctions(db *sql.DB, schema string) ([]*md.FunctionDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryFunctions(db, schema)
}

func (q PGMetadataQuerier) QueryMViews(db *sql.DB, schema string) ([]*md.MViewDef, error) {
	yq, err := q.yamlQuerier()
	if err != nil {
		return nil, err
	}
	return yq.QueryMViews(db, schema)
}

func (q PGMetadataQuerier) QueryPackages(_ *sql.DB, _ string) ([]*md.PackageDef, error) {
	return nil, nil
}

func (q PGMetadataQuerier) QueryPackageBodies(_ *sql.DB, _ string) ([]*md.PackageBodyDef, error) {
	return nil, nil
}

// ── PostgreSQL enrichment hooks ──

// enrichPGRowCounts attaches planner row estimates to the extracted tables from
// pg_class.reltuples (best-effort).
func enrichPGRowCounts(ctx context.Context, db *sql.DB, schema string, tables []*md.TableDef) {
	if len(tables) == 0 {
		return
	}
	rows, err := db.QueryContext(ctx, `
		SELECT c.relname, GREATEST(c.reltuples::float8, 0)::bigint
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1
			AND c.relkind IN ('r', 'p')`, schema)
	if err != nil {
		return
	}
	defer rows.Close()

	byName := make(map[string]*md.TableDef, len(tables))
	for _, tbl := range tables {
		byName[tbl.TableName] = tbl
	}
	for rows.Next() {
		var name string
		var est int64
		if err := rows.Scan(&name, &est); err != nil {
			return
		}
		if tbl, ok := byName[name]; ok && est > 0 {
			tbl.RowCount = int(est)
		}
	}
}

// enrichPGPartitions attaches PARTITION BY definitions to partitioned parent
// tables (best-effort).
func enrichPGPartitions(ctx context.Context, db *sql.DB, schema string, tables []*md.TableDef) {
	for _, tbl := range tables {
		if tbl.Partitioned != "YES" {
			continue
		}
		var partKey string
		err := db.QueryRowContext(ctx,
			`SELECT pg_get_partkeydef((quote_ident($1) || '.' || quote_ident($2))::regclass::oid)`,
			schema, tbl.TableName).Scan(&partKey)
		if err != nil || partKey == "" {
			continue
		}
		tbl.PartitionInfo = "PARTITION BY " + partKey
	}
}

// enrichPGIdentitySequences fills IdentityStart/IdentityIncrement for identity
// columns by resolving their owned sequence (best-effort).
func enrichPGIdentitySequences(ctx context.Context, db *sql.DB, schema string, columns []*md.ColumnDef) {
	for _, col := range columns {
		if col.IsIdentity != "YES" {
			continue
		}
		var seqName sql.NullString
		err := db.QueryRowContext(ctx,
			`SELECT pg_get_serial_sequence(quote_ident($1) || '.' || quote_ident($2), $3)`,
			schema, col.TableName, col.ColumnName).Scan(&seqName)
		if err != nil || !seqName.Valid || seqName.String == "" {
			continue
		}
		seqSchema, seqRel := splitQualifiedName(seqName.String)
		if seqSchema == "" {
			seqSchema = schema
		}
		var startVal, incrVal sql.NullInt64
		err = db.QueryRowContext(ctx,
			`SELECT start_value, increment_by FROM pg_sequences WHERE schemaname = $1 AND sequencename = $2`,
			seqSchema, seqRel).Scan(&startVal, &incrVal)
		if err != nil {
			continue
		}
		if startVal.Valid {
			col.IdentityStart = int(startVal.Int64)
		}
		if incrVal.Valid {
			col.IdentityIncrement = int(incrVal.Int64)
		}
	}
}

// splitQualifiedName splits a possibly double-quoted "schema"."name" (or
// schema.name) into its parts, stripping the quotes.
func splitQualifiedName(s string) (schema, name string) {
	var parts []string
	var cur strings.Builder
	inQuote := false
	for _, r := range s {
		switch {
		case r == '"':
			inQuote = !inQuote
		case r == '.' && !inQuote:
			parts = append(parts, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	parts = append(parts, cur.String())
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	if len(parts) == 1 {
		return "", parts[0]
	}
	return "", s
}
