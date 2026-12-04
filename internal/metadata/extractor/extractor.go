package extractor

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"

	"go.uber.org/zap"

	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor/profile"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor/profiles"
	"github.com/cangyunye/owljdbc"
)

// MetadataQuerier defines per-dialect schema introspection queries.
// Each method returns the metadata objects for the given schema.
// Returning (nil, nil) means the object type is not supported by this querier.
type MetadataQuerier interface {
	Type() string
	QueryTables(db *sql.DB, schema string) ([]*md.TableDef, error)
	QueryColumns(db *sql.DB, schema string) ([]*md.ColumnDef, error)
	QueryPrimaryKeys(db *sql.DB, schema string) ([]*md.PrimaryKeyDef, error)
	QueryIndexes(db *sql.DB, schema string) ([]*md.IndexDef, error)
	QueryForeignKeys(db *sql.DB, schema string) ([]*md.ForeignKeyDef, error)
	QueryViews(db *sql.DB, schema string) ([]*md.ViewDef, error)
	QuerySequences(db *sql.DB, schema string) ([]*md.SequenceDef, error)
	QueryTriggers(db *sql.DB, schema string) ([]*md.TriggerDef, error)
	QuerySynonyms(db *sql.DB, schema string) ([]*md.SynonymDef, error)
	QueryFunctions(db *sql.DB, schema string) ([]*md.FunctionDef, error)
	QueryMViews(db *sql.DB, schema string) ([]*md.MViewDef, error)
	QueryPackages(db *sql.DB, schema string) ([]*md.PackageDef, error)
	QueryPackageBodies(db *sql.DB, schema string) ([]*md.PackageBodyDef, error)
}

var (
	queriersMu      sync.RWMutex
	queriers        = make(map[string]MetadataQuerier)
	defaultProfiles = profile.NewRegistry()
)

func init() {
	builtins, err := profiles.LoadBuiltins()
	if err != nil {
		panic(fmt.Sprintf("load embedded metadata profiles: %v", err))
	}
	defaultProfiles.SetBuiltins(builtins)

	Register(&PGMetadataQuerier{})
	Register(&MySQLMetadataQuerier{})
	Register(&OracleMetadataQuerier{})
	Register(DamengQuerier{OracleMetadataQuerier{OceanBase: true}})
	// OceanBase queriers register from plugin_ob.go (build tag: ob).
}

// Profiles returns the global layered metadata profile registry (embedded
// built-in YAML profiles + user overrides from ~/.owl/migrate/profiles/ +
// optional config-local overrides).
func Profiles() *profile.Registry { return defaultProfiles }

// CoreDataObjects returns the minimal object set required for live data export
// (tables + columns + primary_keys), avoiding unnecessary peripheral dictionary
// queries (views/triggers/packages/mviews/etc.) that often differ on vendor DBs
// such as GoldenDB.
func CoreDataObjects() md.ObjectSet {
	return md.ObjectSet{
		md.ObjectType("tables"):       true,
		md.ObjectType("columns"):      true,
		md.ObjectType("primary_keys"): true,
	}
}

// ExtractOptions controls selective extraction, structured logging, per-call
// profile overrides, and SQL execution trace capture.
type ExtractOptions struct {
	Objects         md.ObjectSet     // nil/empty = extract all 13 object categories
	Logger          *zap.Logger      // optional debug/warn SQL logger
	ProfileOverride *profile.Profile // optional resolved profile override for this run
	Trace           *ExtractTrace    // optional trace sink populated during extraction
}

func (o ExtractOptions) want(obj md.ObjectType) bool {
	if len(o.Objects) == 0 {
		return true
	}
	return o.Objects.Contains(obj)
}

// Register adds a querier to the global registry.
func Register(q MetadataQuerier) {
	queriersMu.Lock()
	defer queriersMu.Unlock()
	t := strings.ToLower(q.Type())
	if _, exists := queriers[t]; exists {
		panic(fmt.Sprintf("metadata querier %q already registered", t))
	}
	queriers[t] = q
}

// Get returns a registered querier by database type.
func Get(dbType string) (MetadataQuerier, error) {
	queriersMu.RLock()
	defer queriersMu.RUnlock()
	q, ok := queriers[strings.ToLower(dbType)]
	if !ok {
		return nil, fmt.Errorf("unsupported source database type %q", dbType)
	}
	return q, nil
}

// profileAlias maps compound/shorthand dialect names to their canonical YAML
// profile name when an exact match isn't registered directly.
func profileAlias(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "goldendb":
		return "goldendb-mysql"
	case "oceanbase":
		return "oceanbase-mysql"
	case "dm", "timesten":
		return "dameng"
	case "postgresql":
		return "postgres"
	case "mariadb":
		return "mysql"
	default:
		return strings.ToLower(strings.TrimSpace(t))
	}
}

// ResolveProfile returns the effective resolved YAML MetadataProfile for dbType.
// Resolution precedence:
//  1. Exact match in Profiles() (local > user > builtin)
//  2. Canonical alias match (e.g. goldendb -> goldendb-mysql, dm -> dameng)
//  3. Base family fallback via normalizeDBType(dbType) (e.g. panweidb-mysql -> postgres)
func ResolveProfile(dbType string) (*profile.Profile, error) {
	t := strings.ToLower(strings.TrimSpace(dbType))
	if t == "" {
		return nil, fmt.Errorf("empty database type")
	}
	if defaultProfiles.Has(t) {
		return defaultProfiles.Resolve(t)
	}
	alias := profileAlias(t)
	if alias != t && defaultProfiles.Has(alias) {
		return defaultProfiles.Resolve(alias)
	}
	base := normalizeDBType(t)
	if base != t && defaultProfiles.Has(base) {
		return defaultProfiles.Resolve(base)
	}
	return nil, fmt.Errorf("no metadata profile found for database type %q", dbType)
}

// normalizeDBType maps compound dialect names (e.g. "goldendb-mysql",
// "oceanbase-oracle") to their base family ("mysql", "oracle", "postgres",
// "dameng", "sqlite3", "duckdb").
func normalizeDBType(t string) string {
	t = strings.ToLower(strings.TrimSpace(t))
	// Check explicit product narrow-dict rules before owljdbc.ProfileFamily so
	// dm/timesten aren't shadowed by their "oracle" connection family.
	if t == "dm" || t == "timesten" {
		return "dameng"
	}
	// If a user custom YAML profile explicitly declares a family, honor it.
	if raw, ok := defaultProfiles.Raw(t); ok && raw.Family != "" && raw.Source != "builtin" {
		return raw.Family
	}
	if f := owljdbc.ProfileFamily(t); f != "" {
		// 外部注册的 agent profile:按声明的语义族复用对应 querier。
		return f
	}
	switch {
	case isPGWireFamily(t):
		return "postgres"
	case strings.HasSuffix(t, "-mysql"):
		return "mysql"
	case t == "oceanbase-oracle-wire":
		return "oracle"
	case strings.HasSuffix(t, "-oracle"):
		return "oracle"
	case t == "goldendb", t == "oceanbase":
		return "mysql"
	default:
		return t
	}
}

// isPGWireFamily reports whether dbType is an openGauss-family product
// (openGaussDB, PanWeiDB). Every one of their SQL compatibility modes — PG, A
// (Oracle) and B (MySQL) — runs on the same kernel and speaks the PG wire
// protocol, so the "-oracle"/"-mysql" suffix selects the DDL/type dialect
// only, never the metadata querier or the bind style.
func isPGWireFamily(t string) bool {
	for _, p := range []string{"opengaussdb", "panweidb"} {
		if t == p || strings.HasPrefix(t, p+"-") {
			return true
		}
	}
	return false
}

// isOceanBaseOracle reports whether the dbType string identifies an
// OceanBase Oracle-compatible tenant, whose dictionary views omit fields that
// native Oracle exposes (collation, identity metadata).
func isOceanBaseOracle(dbType string) bool {
	return dbType == "oceanbase-oracle" || dbType == "oceanbase-oracle-wire"
}

// ListSchemas returns the existing schemas (PG namespaces, MySQL databases or
// Oracle table owners) for a connected database, driven by the resolved YAML
// profile's `schemas` query.
func ListSchemas(db *sql.DB, dbType string) ([]string, error) {
	t := strings.ToLower(strings.TrimSpace(dbType))
	if t == "sqlite3" || t == "duckdb" {
		return []string{"main"}, nil
	}
	p, err := ResolveProfile(dbType)
	if err != nil {
		return nil, fmt.Errorf("unsupported database type %q", dbType)
	}
	return NewYAMLQuerier(p, nil, nil).QuerySchemas(db)
}

// resolveQuerier returns the querier to use for a configured source type.
// YAML profiles (including user overrides and custom DB profiles) take
// precedence for SQL-catalog databases, while embedded PRAGMA databases
// (sqlite3/duckdb) resolve to their compiled Go queriers.
func resolveQuerier(dbType string) (MetadataQuerier, error) {
	return resolveQuerierWithOptions(dbType, ExtractOptions{})
}

func resolveQuerierWithOptions(dbType string, opts ExtractOptions) (MetadataQuerier, error) {
	if opts.ProfileOverride != nil {
		return NewYAMLQuerier(opts.ProfileOverride, opts.Logger, opts.Trace), nil
	}
	t := strings.ToLower(strings.TrimSpace(dbType))
	if t == "sqlite3" || t == "duckdb" {
		return Get(t)
	}
	if p, err := ResolveProfile(dbType); err == nil {
		if opts.Trace != nil {
			opts.Trace.Profile = p.Name
			opts.Trace.ProfileSource = p.Source
		}
		return NewYAMLQuerier(p, opts.Logger, opts.Trace), nil
	}
	if q, err := Get(dbType); err == nil {
		return q, nil
	}
	return Get(normalizeDBType(dbType))
}

// Extract connects to the database and retrieves full schema metadata.
// Returns a fully populated SchemaModel with table definitions, columns,
// primary keys, indexes, foreign keys, views, sequences, and triggers.
func Extract(db *sql.DB, dbType, schema string) (*md.SchemaModel, error) {
	return ExtractWithOptions(context.Background(), db, dbType, schema, ExtractOptions{})
}

// ExtractWithOptions extracts metadata for the requested object subset (or all
// objects when opts.Objects is empty) with structured logging and trace capture.
func ExtractWithOptions(ctx context.Context, db *sql.DB, dbType, schema string, opts ExtractOptions) (*md.SchemaModel, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	querier, err := resolveQuerierWithOptions(dbType, opts)
	if err != nil {
		return nil, err
	}
	// Inject the caller's context so metadata queries honor timeouts and
	// cancellation (Ctrl-C, Web request abort). YAMLQuerier covers every
	// SQL-catalog dialect; sqlite3/duckdb PRAGMA queriers stay untouched.
	if qa, ok := querier.(interface{ setExtractCtx(context.Context) }); ok {
		qa.setExtractCtx(ctx)
	}
	if opts.Logger != nil {
		opts.Logger.Debug("extractor.start",
			zap.String("db_type", dbType),
			zap.String("querier", querier.Type()),
			zap.String("schema", schema),
			zap.Int("object_filter_count", len(opts.Objects)),
		)
	}

	sm := md.NewSchemaModel()

	// 1. Tables (required when selected)
	if opts.want("tables") {
		tables, err := querier.QueryTables(db, schema)
		if err != nil {
			return nil, fmt.Errorf("query tables: %w", err)
		}
		for _, t := range tables {
			if err := sm.AddTable(t); err != nil {
				return nil, fmt.Errorf("add table %s.%s: %w", t.TableSchema, t.TableName, err)
			}
		}
		if len(tables) == 0 {
			return sm, fmt.Errorf("no tables found in schema %q (profile=%s)", schema, querier.Type())
		}
	}

	// 2. Columns
	if opts.want("columns") {
		columns, err := querier.QueryColumns(db, schema)
		if err != nil {
			return nil, fmt.Errorf("query columns: %w", err)
		}
		for _, col := range columns {
			tbl := sm.GetTable(col.TableSchema, col.TableName)
			if tbl != nil {
				tbl.AddColumn(col)
			}
		}
	}

	// 3. Primary keys
	if opts.want("primary_keys") {
		pks, err := querier.QueryPrimaryKeys(db, schema)
		if err != nil {
			return nil, fmt.Errorf("query primary keys: %w", err)
		}
		for _, pk := range pks {
			tbl := sm.GetTable(pk.TableSchema, pk.TableName)
			if tbl != nil {
				tbl.AddPrimaryKey(pk.ConstraintName, pk.ColumnName)
			}
		}
	}

	// 4. Indexes
	if opts.want("indexes") {
		indexes, err := querier.QueryIndexes(db, schema)
		if err != nil {
			return nil, fmt.Errorf("query indexes: %w", err)
		}
		for _, idx := range indexes {
			sm.AddIndex(idx)
		}
	}

	// 5. Foreign keys
	if opts.want("foreign_keys") {
		fks, err := querier.QueryForeignKeys(db, schema)
		if err != nil {
			return nil, fmt.Errorf("query foreign keys: %w", err)
		}
		for _, fk := range fks {
			sm.AddForeignKey(fk)
		}
	}

	// 6. Views (optional)
	if opts.want("views") {
		views, err := querier.QueryViews(db, schema)
		if err != nil {
			return nil, fmt.Errorf("query views: %w", err)
		}
		for _, v := range views {
			sm.AddView(v)
		}
	}

	// 7. Sequences (optional)
	if opts.want("sequences") {
		seqs, err := querier.QuerySequences(db, schema)
		if err != nil {
			return nil, fmt.Errorf("query sequences: %w", err)
		}
		for _, seq := range seqs {
			sm.AddSequence(seq)
		}
	}

	// 8. Triggers (optional)
	if opts.want("triggers") {
		triggers, err := querier.QueryTriggers(db, schema)
		if err != nil {
			return nil, fmt.Errorf("query triggers: %w", err)
		}
		for _, trg := range triggers {
			sm.AddTrigger(trg)
		}
	}

	// 9. Synonyms (optional)
	if opts.want("synonyms") {
		synonyms, err := querier.QuerySynonyms(db, schema)
		if err != nil {
			return nil, fmt.Errorf("query synonyms: %w", err)
		}
		for _, syn := range synonyms {
			sm.AddSynonym(syn)
		}
	}

	// 10. Functions / procedures (optional)
	if opts.want("functions") {
		functions, err := querier.QueryFunctions(db, schema)
		if err != nil {
			return nil, fmt.Errorf("query functions: %w", err)
		}
		for _, fn := range functions {
			sm.AddFunction(fn)
		}
	}

	// 11. Materialized views (optional)
	if opts.want("mviews") {
		mviews, err := querier.QueryMViews(db, schema)
		if err != nil {
			return nil, fmt.Errorf("query materialized views: %w", err)
		}
		for _, mv := range mviews {
			sm.AddMView(mv)
		}
	}

	// 12. Packages (optional, Oracle-style dialects)
	if opts.want("packages") {
		packages, err := querier.QueryPackages(db, schema)
		if err != nil {
			return nil, fmt.Errorf("query packages: %w", err)
		}
		for _, pkg := range packages {
			sm.AddPackage(pkg)
		}
	}
	if opts.want("package_bodies") {
		packageBodies, err := querier.QueryPackageBodies(db, schema)
		if err != nil {
			return nil, fmt.Errorf("query package bodies: %w", err)
		}
		for _, pkg := range packageBodies {
			sm.AddPackageBody(pkg)
		}
	}

	if opts.Logger != nil {
		opts.Logger.Debug("extractor.done",
			zap.String("db_type", dbType),
			zap.String("querier", querier.Type()),
			zap.Int("tables", len(sm.Tables)),
			zap.Int("views", len(sm.Views)),
		)
	}
	return sm, nil
}

// GetQuerySQL returns the exact SQL query executed for a given dialect and
// object type, read directly from the resolved YAML metadata profile (single
// source of truth — never drifts from execution).
func GetQuerySQL(dbType, objectType string) string {
	spec, _ := GetQuerySpec(dbType, objectType)
	if spec == nil {
		return ""
	}
	return strings.TrimSpace(spec.SQL)
}

// GetQuerySpec returns the full resolved QuerySpec (SQL, fallback_sql, binds,
// on_error, mapping) and resolved Profile for a dialect and object type.
func GetQuerySpec(dbType, objectType string) (*profile.QuerySpec, *profile.Profile) {
	p, err := ResolveProfile(dbType)
	if err != nil || p == nil {
		return nil, nil
	}
	obj := profile.CanonicalObjectName(objectType)
	q := p.Queries[obj]
	if q == nil || q.Disabled || strings.TrimSpace(q.SQL) == "" {
		return nil, p
	}
	return q.Clone(), p
}
