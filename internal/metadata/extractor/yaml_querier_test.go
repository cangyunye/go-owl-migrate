package extractor

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor/profile"
)

func TestAllBuiltinProfilesResolveAndValidate(t *testing.T) {
	names := Profiles().ListNames()
	if len(names) < 8 {
		t.Fatalf("expected >= 8 builtin profiles, got %v", names)
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			p, err := Profiles().Resolve(name)
			if err != nil {
				t.Fatalf("Resolve(%q): %v", name, err)
			}
			if err := profile.Validate(p); err != nil {
				t.Fatalf("Validate(%q): %v", name, err)
			}
			if GetQuerySQL(name, "tables") == "" {
				t.Errorf("%q has empty tables SQL", name)
			}
			if GetQuerySQL(name, "columns") == "" {
				t.Errorf("%q has empty columns SQL", name)
			}
			// RenderYAML must succeed and round-trip parse cleanly.
			yml, err := profile.RenderYAML(p)
			if err != nil {
				t.Fatalf("RenderYAML(%q): %v", name, err)
			}
			if !strings.Contains(yml, "name: "+name) {
				t.Errorf("RenderYAML(%q) missing name header", name)
			}
		})
	}
}

func TestGoldenDBMySQL_NullTableColumnsAndIndexFallback(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	// 1. GoldenDB proxy frequently returns NULL for engine/comment/row_format/collation/table_rows.
	mock.ExpectQuery(`FROM information_schema\.tables`).
		WithArgs("gdb_app").
		WillReturnRows(sqlmock.NewRows([]string{
			"table_name", "engine", "table_comment", "row_format", "table_collation", "table_rows",
		}).AddRow("ORDERS", nil, nil, nil, nil, nil))
	// Partition enrichment best-effort (fails cleanly on restricted proxy)
	mock.ExpectQuery(`FROM information_schema\.partitions`).
		WithArgs("gdb_app").
		WillReturnError(errors.New("access denied to information_schema.partitions"))

	// 2. Primary index query with expression fails (MySQL 5.7 / GoldenDB proxy),
	//    then fallback_sql without expression succeeds.
	mock.ExpectQuery(`COALESCE\(expression`).
		WithArgs("gdb_app").
		WillReturnError(errors.New("Error 1054: Unknown column 'expression' in 'field list'"))
	mock.ExpectQuery(`'' AS expression`).
		WithArgs("gdb_app").
		WillReturnRows(sqlmock.NewRows([]string{
			"table_name", "index_name", "uniqueness", "column_name", "seq_in_index", "index_type", "expression",
		}).AddRow("ORDERS", "IDX_CUST", "NONUNIQUE", "CUST_ID", 1, "BTREE", ""))

	// 3. Views fails on GoldenDB proxy -> on_error: warn_empty degrades cleanly.
	mock.ExpectQuery(`FROM information_schema\.views`).
		WithArgs("gdb_app").
		WillReturnError(errors.New("GoldenDB proxy unsupported dictionary view"))

	p, err := ResolveProfile("goldendb")
	if err != nil {
		t.Fatalf("ResolveProfile(goldendb): %v", err)
	}
	if p.Name != "goldendb-mysql" {
		t.Fatalf("goldendb resolved to %q, want goldendb-mysql", p.Name)
	}

	trace := &ExtractTrace{}
	yq := NewYAMLQuerier(p, nil, trace)

	tables, err := yq.QueryTables(db, "gdb_app")
	if err != nil {
		t.Fatalf("QueryTables: %v", err)
	}
	if len(tables) != 1 || tables[0].TableName != "ORDERS" || tables[0].RowFormat != "" || tables[0].RowCount != 0 {
		t.Fatalf("unexpected tables: %+v", tables)
	}

	indexes, err := yq.QueryIndexes(db, "gdb_app")
	if err != nil {
		t.Fatalf("QueryIndexes fallback failed: %v", err)
	}
	if len(indexes) != 1 || indexes[0].IndexName != "IDX_CUST" || indexes[0].ColumnName != "CUST_ID" {
		t.Fatalf("unexpected indexes: %+v", indexes)
	}

	views, err := yq.QueryViews(db, "gdb_app")
	if err != nil {
		t.Fatalf("QueryViews should warn_empty on GoldenDB, got error: %v", err)
	}
	if len(views) != 0 {
		t.Fatalf("expected empty views, got %+v", views)
	}

	// Verify trace captured fallback_ok and warn_empty statuses for observability.
	if len(trace.Entries) != 3 {
		t.Fatalf("expected 3 trace entries, got %d", len(trace.Entries))
	}
	if trace.Entries[1].Status != "fallback_ok" || trace.Entries[1].FallbackIndex != 1 {
		t.Errorf("indexes trace = %+v, want fallback_ok index=1", trace.Entries[1])
	}
	if trace.Entries[2].Status != "warn_empty" || trace.Entries[2].Warning == "" {
		t.Errorf("views trace = %+v, want warn_empty with warning", trace.Entries[2])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet sqlmock expectations: %v", err)
	}
}

func TestGoldenDBOracle_NarrowDictionaryAndSelectiveDataExport(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	// GoldenDB Oracle SQL must omit collation and all_tab_identity_cols.
	colSQL := GetQuerySQL("goldendb-oracle", "columns")
	if strings.Contains(strings.ToLower(colSQL), "collation") || strings.Contains(strings.ToLower(colSQL), "all_tab_identity_cols") {
		t.Fatalf("goldendb-oracle columns SQL must omit collation and all_tab_identity_cols, got:\n%s", colSQL)
	}

	// Selective extraction with CoreDataObjects() must ONLY run tables, columns, primary_keys
	// (never touching indexes, views, mviews, synonyms, triggers, packages).
	mock.ExpectQuery(regexp.QuoteMeta("FROM all_tables t")).
		WithArgs("APP").
		WillReturnRows(sqlmock.NewRows([]string{"table_name", "tablespace_name", "num_rows", "comments", "temporary"}).
			AddRow("T_USER", nil, 100, nil, nil))
	mock.ExpectQuery(regexp.QuoteMeta("FROM all_part_tables")).
		WithArgs("APP").
		WillReturnError(errors.New("ORA-00942"))
	mock.ExpectQuery(regexp.QuoteMeta("FROM all_tab_columns c")).
		WithArgs("APP").
		WillReturnRows(sqlmock.NewRows([]string{
			"table_name", "column_name", "ordinal_position", "data_type",
			"data_length", "data_precision", "data_scale", "nullable",
			"data_default", "comments", "char_used", "charset",
		}).AddRow("T_USER", "ID", 1, "NUMBER", 22, 10, 0, "N", nil, nil, "B", "UTF8"))
	mock.ExpectQuery(regexp.QuoteMeta("FROM all_cons_columns cc")).
		WithArgs("APP").
		WillReturnRows(sqlmock.NewRows([]string{"table_name", "constraint_name", "column_name", "position"}).
			AddRow("T_USER", "PK_T_USER", "ID", 1))

	trace := &ExtractTrace{}
	sm, err := ExtractWithOptions(context.Background(), db, "goldendb-oracle", "APP", ExtractOptions{
		Objects: CoreDataObjects(),
		Trace:   trace,
	})
	if err != nil {
		t.Fatalf("ExtractWithOptions(CoreDataObjects): %v", err)
	}
	tbl := sm.GetTable("APP", "T_USER")
	if tbl == nil || len(tbl.Columns) != 1 || len(tbl.PrimaryKeys) != 1 {
		t.Fatalf("unexpected extracted table: %+v", tbl)
	}
	if len(trace.Entries) != 3 {
		t.Fatalf("CoreDataObjects should run exactly 3 core queries, ran %d: %+v", len(trace.Entries), trace.Entries)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestCustomYAMLProfile_ViewsSynonymsSequencesAndDryRun(t *testing.T) {
	const customYAML = `
version: 1
name: acmedb
display_name: "AcmeDB Custom"
family: oracle
placeholder: "?"
jdbc:
  driver_class: com.acme.jdbc.Driver
  jar_globs: ["acme-jdbc-*.jar"]
  url_template: "jdbc:acme://{host}:{port}/{database}"
  dsn_syntax: url
queries:
  views:
    sql: "SELECT v_name, v_sql, v_note FROM sys_views WHERE owner = ?"
    binds: ["schema"]
    mapping:
      view_name: v_name
      view_definition: v_sql
      view_comment: v_note
  synonyms:
    sql: "SELECT s_name, s_owner, dst_owner, dst_obj, pub_flag FROM sys_synonyms WHERE s_owner = ?"
    binds: ["schema"]
    mapping:
      synonym_name: s_name
      synonym_schema: s_owner
      target_schema: dst_owner
      target_name: dst_obj
      is_public: { col: pub_flag, transform: yes_no }
  sequences:
    sql: "SELECT q_name, q_start, q_step, q_min, q_max, q_cycle, q_cache FROM sys_seq WHERE owner = ?"
    binds: ["schema"]
    mapping:
      sequence_name: q_name
      start_value: q_start
      increment_by: q_step
      min_value: q_min
      max_value: q_max
      cycle: { col: q_cycle, transform: yes_no }
      cache_size: q_cache
`
	p, err := profile.Parse([]byte(customYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := profile.Validate(p); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	Profiles().PutUserProfile(p)
	defer Profiles().DeleteUserProfile("acmedb")

	// Capabilities must reflect custom YAML's declared objects.
	caps := Capabilities("acmedb")
	for _, want := range []md.ObjectType{"views", "synonyms", "sequences"} {
		if !caps.Contains(want) {
			t.Errorf("Capabilities(acmedb) missing %q", want)
		}
	}
	if caps.Contains("packages") {
		t.Errorf("Capabilities(acmedb) should not include packages")
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`FROM sys_synonyms`).
		WithArgs("HR").
		WillReturnRows(sqlmock.NewRows([]string{"s_name", "s_owner", "dst_owner", "dst_obj", "pub_flag"}).
			AddRow("SYN_EMP", "HR", "CORE", "EMP", "1"))

	resolved, err := ResolveProfile("acmedb")
	if err != nil {
		t.Fatalf("ResolveProfile(acmedb): %v", err)
	}
	res := NewYAMLQuerier(resolved, nil, nil).DryRunObject(context.Background(), db, "synonyms", "HR", 10)
	if res.Status != "ok" || res.Error != "" {
		t.Fatalf("DryRunObject failed: %+v", res)
	}
	syns, ok := res.MappedIR.([]*md.SynonymDef)
	if !ok || len(syns) != 1 {
		t.Fatalf("unexpected MappedIR: %#v", res.MappedIR)
	}
	if syns[0].SynonymName != "SYN_EMP" || syns[0].TargetSchema != "CORE" || syns[0].TargetName != "EMP" || syns[0].IsPublic != "YES" {
		t.Fatalf("unexpected synonym IR: %+v", syns[0])
	}
}

func TestUserSelfOverrideInheritsBuiltin(t *testing.T) {
	overrideYAML := `
name: goldendb-mysql
queries:
  tables:
    sql: "SELECT custom_tbl AS table_name FROM my_gdb_tables WHERE db = ?"
    binds: ["schema"]
    mapping:
      table_name: table_name
`
	p, err := profile.Parse([]byte(overrideYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	Profiles().PutUserProfile(p)
	defer Profiles().DeleteUserProfile("goldendb-mysql")

	resolved, err := ResolveProfile("goldendb-mysql")
	if err != nil {
		t.Fatalf("ResolveProfile: %v", err)
	}
	if resolved.Source != "override" {
		t.Errorf("Source = %q, want override", resolved.Source)
	}
	if !strings.Contains(GetQuerySQL("goldendb-mysql", "tables"), "my_gdb_tables") {
		t.Errorf("tables query not overridden: %s", GetQuerySQL("goldendb-mysql", "tables"))
	}
	// Columns query must still be inherited from builtin goldendb-mysql!
	if !strings.Contains(GetQuerySQL("goldendb-mysql", "columns"), "information_schema.columns") {
		t.Errorf("columns query should be inherited from builtin, got: %s", GetQuerySQL("goldendb-mysql", "columns"))
	}
}
