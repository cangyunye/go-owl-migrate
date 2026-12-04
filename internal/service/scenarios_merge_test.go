package service

import (
	"testing"

	"github.com/cangyunye/go-owl-migrate/internal/config"
)

func TestMergeScenarioConfigPreservesAdvancedFields(t *testing.T) {
	base := &config.Config{
		General: config.GeneralConfig{LogLevel: "debug", LogFormat: "json"},
		Agent: config.AgentConfig{
			JarsDir:  "/opt/jars",
			AgentJar: "/opt/jars/owl-agent.jar",
			JavaHome: "/opt/jdk17",
		},
		Metadata: config.MetadataConfig{
			Type:    "database",
			Profile: "/opt/profiles/custom-gdb.yaml",
		},
		OwlJDBC: config.OwlJDBCConfig{
			Profiles: map[string]config.OwlJDBCProfileSpec{
				"mygdb": {
					DriverClass: "com.gdb.Driver",
					JarGlobs:    []string{"gdb-*.jar"},
					Family:      "mysql",
					URLTemplate: "jdbc:mysql://{host}:{port}/{database}",
				},
			},
		},
		DDL: config.DDLConfig{
			TypeOverrides:      map[string]string{"DECIMAL": "NUMERIC(%p,%s)"},
			ColumnTypes:        map[string]string{"APP.T.AMT": "DECIMAL(18,4)"},
			NoQuoteIdentifiers: true,
		},
		Export: config.ExportConfig{
			Format:       "tsv",
			Filters:      map[string]string{"APP.ORDERS": "status = 'PAID'"},
			FiltersCheck: "count",
			Columns: config.ExportColumnsConfig{
				Include: map[string][]string{"APP.ORDERS": {"id", "amt"}},
			},
		},
		Import: config.ImportConfig{
			Target: config.ImportTargetConfig{
				TruncateBefore:     false,
				DisableConstraints: true,
			},
			Batch: config.ImportBatchConfig{
				UseCopy:     true,
				ErrorPolicy: "stop",
			},
		},
	}

	// Simulate #/migrate updating only table selection without resending advanced fields.
	vals := map[string]string{
		"metadata_type": "database",
		"source_type":   "goldendb-mysql",
		"source_dsn":    "u:p@tcp(127.0.0.1:3306)/app",
		"source_schema": "app",
		"target_type":   "postgres",
		"target_dsn":    "host=127.0.0.1 port=5432 dbname=app user=pg password=pw sslmode=disable",
		"target_schema": "public",
		"tables":        "ORDERS",
	}

	merged, err := MergeScenarioConfig(base, "migrate", vals)
	if err != nil {
		t.Fatalf("MergeScenarioConfig: %v", err)
	}
	if len(merged.OwlJDBC.Profiles) != 1 || merged.OwlJDBC.Profiles["mygdb"].DriverClass != "com.gdb.Driver" {
		t.Errorf("owljdbc.profiles lost: %+v", merged.OwlJDBC.Profiles)
	}
	if merged.Agent.JavaHome != "/opt/jdk17" || merged.Agent.AgentJar != "/opt/jars/owl-agent.jar" {
		t.Errorf("agent java_home/agent_jar lost: %+v", merged.Agent)
	}
	if merged.Metadata.Profile != "/opt/profiles/custom-gdb.yaml" {
		t.Errorf("metadata.profile lost: %q", merged.Metadata.Profile)
	}
	if merged.Export.Filters["APP.ORDERS"] != "status = 'PAID'" {
		t.Errorf("export.filters lost: %+v", merged.Export.Filters)
	}
	if len(merged.Export.Columns.Include["APP.ORDERS"]) != 2 {
		t.Errorf("export.columns lost: %+v", merged.Export.Columns)
	}
	if merged.Export.Format != "tsv" {
		t.Errorf("export.format = %q, want preserved tsv", merged.Export.Format)
	}
	if merged.DDL.ColumnTypes["APP.T.AMT"] != "DECIMAL(18,4)" || !merged.DDL.NoQuoteIdentifiers {
		t.Errorf("ddl overrides lost: %+v", merged.DDL)
	}
	if merged.Import.Target.TruncateBefore {
		t.Errorf("truncate_before = true, want preserved false when form omits field")
	}
	if !merged.Import.Batch.UseCopy || merged.Import.Batch.ErrorPolicy != "stop" {
		t.Errorf("import batch settings lost: %+v", merged.Import.Batch)
	}
}

func TestScenarioExportFormatAndTruncateToggle(t *testing.T) {
	cfg, err := BuildScenarioConfig("export", map[string]string{
		"source_type":         "goldendb-mysql",
		"source_dsn":          "u:p@tcp(127.0.0.1:3306)/app",
		"source_schema":       "app",
		"source_channel":      "agent",
		"export_format":       "tsv",
		"export_batch_method": "offset",
		"tables":              "T1,T2",
	})
	if err != nil {
		t.Fatalf("BuildScenarioConfig(export): %v", err)
	}
	if cfg.Export.Format != "tsv" || cfg.Export.Batch.Method != "offset" {
		t.Fatalf("export format/method = %q/%q, want tsv/offset", cfg.Export.Format, cfg.Export.Batch.Method)
	}

	impCfg, err := BuildScenarioConfig("import", map[string]string{
		"data_dir":        "./out/",
		"target_type":     "postgres",
		"target_dsn":      "host=127.0.0.1",
		"target_schema":   "public",
		"truncate_before": "false",
	})
	if err != nil {
		t.Fatalf("BuildScenarioConfig(import): %v", err)
	}
	if impCfg.Import.Target.TruncateBefore {
		t.Errorf("expected truncate_before=false")
	}
	fv := ExtractFormValues(impCfg)
	if fv["truncate_before"] != "false" {
		t.Errorf("ExtractFormValues truncate_before = %q, want false", fv["truncate_before"])
	}
}

// Regression: a plain migrate config round-tripped through the web form used
// to (a) grow a fully-populated online: block out of ApplyDefaults-filled
// base values, and (b) silently drop advanced knobs (export.csv, batch
// page_size, import.data_transforms, DDL switches) the form does not model.
func TestMergeScenarioConfig_NoOnlineBleedAndKeepsAdvancedFields(t *testing.T) {
	base := &config.Config{
		Source: config.DBConfig{Type: "mysql", DSN: "u:p@tcp(127.0.0.1:3306)/shop"},
		Export: config.ExportConfig{
			CSV:    config.ExportCSVConfig{Delimiter: ";", Encoding: "gbk"},
			Batch:  config.BatchConfig{Method: "keyset", PageSize: 8000},
			Tables: config.TableListConfig{Exclude: config.TableExcludeConfig{Glob: []string{"tmp_*"}}},
		},
		Import: config.ImportConfig{
			DataTransforms: config.DataTransforms{DatetimeFormat: "yyyyMMddHHmmss", TrimStrings: true},
		},
		DDL: config.DDLConfig{IncludeDrop: true, BooleanMapping: map[string]bool{"Y": true, "N": false}},
	}
	base.ApplyDefaults() // mirrors the serve-side active config

	cfg, err := MergeScenarioConfig(base, "migrate", map[string]string{
		"source_type": "mysql",
		"source_dsn":  "u:p@tcp(127.0.0.1:3306)/shop",
		"target_type": "postgres",
		"tables":      "*",
	})
	if err != nil {
		t.Fatalf("MergeScenarioConfig: %v", err)
	}
	if !cfg.Online.IsZero() {
		t.Errorf("plain migrate config grew an online section: %+v", cfg.Online)
	}
	if cfg.Export.CSV.Delimiter != ";" || cfg.Export.CSV.Encoding != "gbk" {
		t.Errorf("export.csv dropped: %+v", cfg.Export.CSV)
	}
	if cfg.Export.Batch.PageSize != 8000 || cfg.Export.Batch.Method != "keyset" {
		t.Errorf("export.batch dropped: %+v", cfg.Export.Batch)
	}
	if !cfg.Export.Tables.Exclude.IsZero() == false && len(cfg.Export.Tables.Exclude.Glob) != 1 {
		t.Errorf("export.tables.exclude dropped: %+v", cfg.Export.Tables.Exclude)
	}
	if cfg.Import.DataTransforms.DatetimeFormat != "yyyyMMddHHmmss" || !cfg.Import.DataTransforms.TrimStrings {
		t.Errorf("import.data_transforms dropped: %+v", cfg.Import.DataTransforms)
	}
	if !cfg.DDL.IncludeDrop || len(cfg.DDL.BooleanMapping) != 2 {
		t.Errorf("advanced DDL switches dropped: %+v", cfg.DDL)
	}
}
