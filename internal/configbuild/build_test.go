package configbuild

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/cangyunye/go-owl-migrate/internal/config"
)

// `owl-migrate init --scenario X` writes what these builders return and every
// later command reloads that file through config.Load, so each scenario must
// produce a config Load accepts. Source-only scenarios (export,
// export-metadata, export-insert) are built without any target side.
func TestBuildScenarioConfig_LoadsForEveryScenario(t *testing.T) {
	t.Setenv("OWL_MIGRATE_HOME", t.TempDir())
	const (
		srcDSN = "u:p@tcp(127.0.0.1:3306)/app"
		tgtDSN = "host=127.0.0.1 port=5432 dbname=app user=pg password=pw sslmode=disable"
	)
	cases := []struct {
		scenario string
		target   string // target type the scenario is built with ("" = none)
	}{
		{"export", ""},
		{"export-metadata", ""},
		{"export-insert", ""},
		{"export-ddl", "postgres"},
		{"gen-select", "postgres"},
		{"validate", "postgres"},
		{"import", "postgres"},
		{"migrate", "postgres"},
	}
	for _, tc := range cases {
		t.Run(tc.scenario, func(t *testing.T) {
			cfg := BuildScenarioConfig(tc.scenario, "goldendb", srcDSN, "app", tc.target, tgtDSN, "public", "database")
			if cfg == nil {
				t.Fatalf("%s: nil config", tc.scenario)
			}
			data, err := yaml.Marshal(cfg)
			if err != nil {
				t.Fatalf("%s: marshal: %v", tc.scenario, err)
			}
			path := filepath.Join(t.TempDir(), tc.scenario+".yaml")
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := config.Load(path); err != nil {
				t.Fatalf("config.Load(%s config): %v\n%s", tc.scenario, err, data)
			}
		})
	}
}
