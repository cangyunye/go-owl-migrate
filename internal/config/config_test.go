package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTargetDialect_InheritsFromTargetType(t *testing.T) {
	tests := []struct {
		name          string
		targetType    string
		targetDialect string
		want          string
		wantErr       string
	}{
		{"inherits target.type", "postgres", "", "postgres", ""},
		{"alias and case normalized", "PostgreSQL", "", "postgres", ""},
		{"mariadb alias", "mariadb", "", "mysql", ""},
		{"explicit target_dialect wins", "mysql", "oracle", "oracle", ""},
		// Source-only configs (export data / export-metadata) carry no target
		// side at all: Load leaves the dialect empty instead of rejecting them.
		{"both empty stays empty", "", "", "", ""},
		{"unknown dialect rejected", "", "nosuchdb", "", "unknown ddl.target_dialect"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{}
			cfg.Metadata.Type = "csv"
			cfg.Metadata.CSV.Path = "./m/"
			cfg.Target.Type = tt.targetType
			cfg.DDL.TargetDialect = tt.targetDialect

			cfg.ApplyDefaults()
			err := cfg.validate()

			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("validate() = %v, want error containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("validate(): unexpected error: %v", err)
			}
			if cfg.DDL.TargetDialect != tt.want {
				t.Errorf("DDL.TargetDialect = %q, want %q", cfg.DDL.TargetDialect, tt.want)
			}
		})
	}
}

// A data-export config has a source but no target and no ddl section — the
// shape `init --scenario export` and the web export form produce. Load must
// accept it; only DDL-emitting commands demand a target dialect.
func TestLoad_SourceOnlyExportConfigNeedsNoTargetDialect(t *testing.T) {
	t.Setenv("OWL_MIGRATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "export.yaml")
	yamlText := `metadata:
  type: database
source:
  type: goldendb
  dsn: "u:p@tcp(127.0.0.1:3306)/app"
  schema: app
export:
  output_dir: ./output/data/
  format: csv
`
	if err := os.WriteFile(path, []byte(yamlText), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load(source-only export config): %v", err)
	}
	if cfg.DDL.TargetDialect != "" {
		t.Fatalf("DDL.TargetDialect = %q, want it left empty", cfg.DDL.TargetDialect)
	}
	if err := cfg.RequireTargetDialect("export ddl"); err == nil ||
		!strings.Contains(err.Error(), "ddl.target_dialect is required for export ddl") {
		t.Fatalf("RequireTargetDialect = %v, want the export ddl requirement", err)
	}

	cfg.DDL.TargetDialect = "goldendb-oracle"
	if err := cfg.RequireTargetDialect("migrate"); err != nil {
		t.Fatalf("RequireTargetDialect with dialect set: %v", err)
	}
}

func TestTableFilter_Match(t *testing.T) {
	tests := []struct {
		name   string
		filter TableFilterConfig
		schema string
		table  string
		want   bool
	}{
		{
			name:   "wildcard include matches everything",
			filter: TableFilterConfig{Include: []string{"*"}},
			schema: "SCOTT", table: "EMP",
			want: true,
		},
		{
			name:   "exact include matches",
			filter: TableFilterConfig{Include: []string{"SCOTT.EMP"}},
			schema: "SCOTT", table: "EMP",
			want: true,
		},
		{
			name:   "exact include no match",
			filter: TableFilterConfig{Include: []string{"HR.DEPT"}},
			schema: "SCOTT", table: "EMP",
			want: false,
		},
		{
			name: "glob exclude matches",
			filter: TableFilterConfig{
				Include: []string{"*"},
				Exclude: TableExcludeConfig{Glob: []string{"*_LOG"}},
			},
			schema: "SCOTT", table: "ERR_LOG",
			want: false,
		},
		{
			name: "glob exclude no match",
			filter: TableFilterConfig{
				Include: []string{"*"},
				Exclude: TableExcludeConfig{Glob: []string{"*_LOG"}},
			},
			schema: "SCOTT", table: "EMP",
			want: true,
		},
		{
			name: "regex exclude matches Oracle recycle bin",
			filter: TableFilterConfig{
				Include: []string{"*"},
				Exclude: TableExcludeConfig{Regex: []string{`^BIN\$`}},
			},
			schema: "SCOTT", table: "BIN$abc123",
			want: false,
		},
		{
			name: "schema exclude",
			filter: TableFilterConfig{
				Include: []string{"*"},
				Exclude: TableExcludeConfig{Schemas: []string{"SYS", "SYSTEM"}},
			},
			schema: "SYS", table: "SOME_TABLE",
			want: false,
		},
		{
			name: "exact table exclude",
			filter: TableFilterConfig{
				Include: []string{"*"},
				Exclude: TableExcludeConfig{Tables: []string{"SCOTT.TEMP_DATA"}},
			},
			schema: "SCOTT", table: "TEMP_DATA",
			want: false,
		},
		{
			name:   "glob include schema pattern",
			filter: TableFilterConfig{Include: []string{"SCOTT.*"}},
			schema: "SCOTT", table: "EMP",
			want: true,
		},
		{
			name:   "glob include schema pattern no match",
			filter: TableFilterConfig{Include: []string{"HR.*"}},
			schema: "SCOTT", table: "EMP",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MatchTable(tt.filter, tt.schema, tt.table)
			if got != tt.want {
				t.Errorf("MatchTable(%v, %q, %q) = %v, want %v",
					tt.filter, tt.schema, tt.table, got, tt.want)
			}
		})
	}
}

func loadYAML(data []byte) (*Config, error) {
	f, err := os.CreateTemp("", "owl-test-*.yaml")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())

	if _, err := f.Write(data); err != nil {
		f.Close()
		return nil, err
	}
	f.Close()

	return Load(f.Name())
}

// The per-table cap on stored differences is a tri-state: an absent key is
// the shipped cap, 0 is "no cap", a negative value is a mistake. An int
// could not tell the first two apart, and the cap was never applied.
func TestDiffConfig_MaxDiffRowsPerTable(t *testing.T) {
	cfg, err := loadYAML([]byte("metadata: {type: database}\nsource: {type: mysql, dsn: a}\ntarget: {type: mysql, dsn: b}\ndiff: {tables: {include: ['app.*']}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Diff.MaxDiffRowsPerTable != nil {
		t.Errorf("absent key parsed as %d, want nil (the shipped cap)", *cfg.Diff.MaxDiffRowsPerTable)
	}
	cfg, err = loadYAML([]byte("metadata: {type: database}\nsource: {type: mysql, dsn: a}\ntarget: {type: mysql, dsn: b}\ndiff: {max_diff_rows_per_table: 0}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Diff.MaxDiffRowsPerTable == nil || *cfg.Diff.MaxDiffRowsPerTable != 0 {
		t.Errorf("max_diff_rows_per_table: 0 parsed as %v, want an explicit 0", cfg.Diff.MaxDiffRowsPerTable)
	}
	if _, err := loadYAML([]byte("metadata: {type: database}\nsource: {type: mysql, dsn: a}\ntarget: {type: mysql, dsn: b}\ndiff: {max_diff_rows_per_table: -1}\n")); err == nil {
		t.Error("a negative max_diff_rows_per_table must be rejected")
	}
}

func TestPoolConfig_Parse(t *testing.T) {
	yamlData := []byte(`
metadata:
  type: csv
  csv:
    path: ./testdata/csv/
ddl:
  target_dialect: postgres
source:
  type: postgres
  dsn: "host=127.0.0.1 port=5432 dbname=test user=u password=p sslmode=disable"
  connect_timeout: "10s"
  query_timeout: "5m"
  pool:
    max_open_conns: 20
    max_idle_conns: 8
    conn_max_lifetime: "1h"
    conn_max_idle_time: "10m"
`)
	cfg, err := loadYAML(yamlData)
	if err != nil {
		t.Fatalf("load yaml: %v", err)
	}

	p := cfg.Source.Pool
	if p.MaxOpenConns != 20 {
		t.Errorf("MaxOpenConns = %d, want 20", p.MaxOpenConns)
	}
	if p.MaxIdleConns != 8 {
		t.Errorf("MaxIdleConns = %d, want 8", p.MaxIdleConns)
	}
	if p.ConnMaxLifetime != "1h" {
		t.Errorf("ConnMaxLifetime = %q, want %q", p.ConnMaxLifetime, "1h")
	}
	if p.ConnMaxIdleTime != "10m" {
		t.Errorf("ConnMaxIdleTime = %q, want %q", p.ConnMaxIdleTime, "10m")
	}
	if cfg.Source.ConnectTimeout != "10s" {
		t.Errorf("ConnectTimeout = %q, want %q", cfg.Source.ConnectTimeout, "10s")
	}
	if cfg.Source.QueryTimeout != "5m" {
		t.Errorf("QueryTimeout = %q, want %q", cfg.Source.QueryTimeout, "5m")
	}
}

func TestPoolConfig_Defaults(t *testing.T) {
	yamlData := []byte(`
metadata:
  type: csv
  csv:
    path: ./testdata/csv/
ddl:
  target_dialect: postgres
source:
  type: postgres
  dsn: "host=127.0.0.1 dbname=test"
`)
	cfg, err := loadYAML(yamlData)
	if err != nil {
		t.Fatalf("load yaml: %v", err)
	}

	p := cfg.Source.Pool
	if p.MaxOpenConns != 0 {
		t.Errorf("default MaxOpenConns = %d, want 0", p.MaxOpenConns)
	}
	if p.MaxIdleConns != 0 {
		t.Errorf("default MaxIdleConns = %d, want 0", p.MaxIdleConns)
	}
	if p.ConnMaxLifetime != "" {
		t.Errorf("default ConnMaxLifetime = %q, want empty", p.ConnMaxLifetime)
	}
}

func TestPoolConfig_IsZero(t *testing.T) {
	tests := []struct {
		name string
		pool PoolConfig
		want bool
	}{
		{"zero value", PoolConfig{}, true},
		{"max_open set", PoolConfig{MaxOpenConns: 10}, false},
		{"max_idle set", PoolConfig{MaxIdleConns: 5}, false},
		{"lifetime set", PoolConfig{ConnMaxLifetime: "30m"}, false},
		{"idle_time set", PoolConfig{ConnMaxIdleTime: "5m"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.pool.isZero(); got != tt.want {
				t.Errorf("PoolConfig.isZero() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDBConfig_IsZero_WithPool(t *testing.T) {
	tests := []struct {
		name string
		cfg  DBConfig
		want bool
	}{
		{"all zero", DBConfig{}, true},
		{"type only", DBConfig{Type: "postgres"}, false},
		{"pool only", DBConfig{Pool: PoolConfig{MaxOpenConns: 5}}, false},
		{"connect_timeout only", DBConfig{ConnectTimeout: "10s"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.isZero(); got != tt.want {
				t.Errorf("DBConfig.isZero() = %v, want %v", got, tt.want)
			}
		})
	}
}
