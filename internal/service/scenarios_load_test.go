package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/cangyunye/go-owl-migrate/internal/config"
)

// Web jobs run `owl-migrate <cmd> -c <file>` in a worker subprocess, so the
// saved form config must be loadable: a config config.Load rejects only fails
// after the job has started (the export form used to omit the target dialect
// that Load demanded unconditionally).
func TestScenarioFormConfigsLoad(t *testing.T) {
	t.Setenv("OWL_MIGRATE_HOME", t.TempDir())
	merge := func(base, extra map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range base {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	source := map[string]string{
		"metadata_type": "database",
		"source_type":   "goldendb",
		"source_dsn":    "u:p@tcp(127.0.0.1:3306)/app",
		"source_schema": "app",
	}
	target := map[string]string{
		"target_type":     "postgres",
		"target_dsn":      "host=127.0.0.1 port=5432 dbname=app user=pg password=pw sslmode=disable",
		"target_schema":   "public",
		"truncate_before": "false",
	}
	cases := map[string]map[string]string{
		"export":          source,
		"export-metadata": source,
		"export-ddl":      merge(source, map[string]string{"target_type": "postgres"}),
		"gen-select":      merge(source, map[string]string{"target_type": "postgres"}),
		"validate":        merge(source, map[string]string{"target_type": "postgres"}),
		"import":          merge(map[string]string{"metadata_type": "csv", "data_dir": "./output/data/"}, target),
		"migrate":         merge(source, target),
	}
	for name, values := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, err := MergeScenarioConfig(nil, name, values)
			if err != nil {
				t.Fatalf("MergeScenarioConfig(%s): %v", name, err)
			}
			data, err := yaml.Marshal(cfg)
			if err != nil {
				t.Fatalf("%s: marshal: %v", name, err)
			}
			path := filepath.Join(t.TempDir(), name+".yaml")
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := config.Load(path); err != nil {
				t.Fatalf("config.Load(%s form config): %v\n%s", name, err, data)
			}
		})
	}
}

// config.Load no longer demands a target dialect, so the generators that need
// one must name the missing setting themselves instead of failing on an
// empty dialect lookup.
func TestGenerateDDLAndSelectNameTheMissingTargetDialect(t *testing.T) {
	sm := ddlFixture(t)
	cfg := ddlCfg("oracle")
	cfg.DDL.TargetDialect = ""

	if _, err := GenerateDDL(sm, cfg, nil, nil, t.TempDir()); err == nil ||
		!strings.Contains(err.Error(), "ddl.target_dialect is required for export ddl") {
		t.Fatalf("GenerateDDL without target dialect = %v, want the export ddl requirement", err)
	}
	if _, err := GenerateSelect(sm, cfg, nil, "", 0, nil, t.TempDir()); err == nil ||
		!strings.Contains(err.Error(), "ddl.target_dialect is required for gen-select") {
		t.Fatalf("GenerateSelect without target dialect = %v, want the gen-select requirement", err)
	}
}
