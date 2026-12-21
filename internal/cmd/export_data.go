package cmd

import (
	"context"
	"fmt"
	"strings"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
	_ "github.com/sijms/go-ora/v2"
	"github.com/spf13/cobra"

	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor"
	"github.com/cangyunye/go-owl-migrate/internal/service"
	"github.com/cangyunye/go-owl-migrate/internal/transfer/exporter"
)

func exportDataCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "data",
		Short: "Export data from source database or CSV/XLSX to output files",
		Long: `Exports table data from a live database, CSV files, or XLSX files.

Online mode (requires config with source.type/source.dsn):
  owl-migrate export data -c ./migrate.yaml -o ./output/data/

Offline CSV mode (no database needed):
  owl-migrate export data -d ./data/ -o ./output/sql/ --format sql

Offline XLSX mode (no database needed):
  owl-migrate export data --xlsx ./data.xlsx -o ./output/xlsx/ --format xlsx

Supported output formats: csv (default), sql, xlsx, tsv`,
	}

	var (
		outputDir  string
		noQuote    bool
		dataDir    string
		xlsxPath   string
		format     string
		tablesFlag string
		whereFlag  string
	)
	cmd.Flags().StringVarP(&outputDir, "output", "o", "./output/data/", "output directory for export files")
	cmd.Flags().BoolVar(&noQuote, "no-quote-identifiers", false, "do not quote identifiers (bare names, for compatibility)")
	cmd.Flags().StringVarP(&dataDir, "data", "d", "", "directory containing CSV data files (offline mode)")
	cmd.Flags().StringVar(&xlsxPath, "xlsx", "", "path to xlsx file with @ data sheets (offline mode)")
	cmd.Flags().StringVar(&format, "format", "", "output format: csv (default), sql, xlsx, tsv")
	cmd.Flags().StringVar(&tablesFlag, "tables", "", "comma-separated tables to export (overrides export.tables.include; supports schema.table)")
	cmd.Flags().StringVar(&whereFlag, "where", "", `filtered export: "PATTERN: where-fragment" entries, comma-separated (overrides export.filters); e.g. 'SCOTT.EMP: deptno=20'`)

	cmd.RunE = func(cmd *cobra.Command, args []string) (retErr error) {
		cfg, err := loadConfigFile(true)
		if err != nil {
			return err
		}
		// 配置里的 export.output_dir 生效于未显式传 -o 时（此前被 flag
		// 默认值无视，配置写了目录也永远导到 ./output/data/）。
		if !cmd.Flags().Changed("output") && cfg.Export.OutputDir != "" {
			outputDir = cfg.Export.OutputDir
		}
		if include := splitTableList(tablesFlag); len(include) > 0 {
			cfg.Export.Tables.Include = include
		}
		if cmd.Flags().Changed("where") {
			w, err := splitWhereList(whereFlag)
			if err != nil {
				return err
			}
			cfg.Export.Filters = w
		}
		if cmd.Flags().Changed("no-quote-identifiers") {
			cfg.DDL.NoQuoteIdentifiers = noQuote
		}
		if cmd.Flags().Changed("format") {
			cfg.Export.Format = format
		}

		var pw *service.ProgressWriter
		if progressDB != "" && jobID != "" {
			if w, e := service.NewProgressWriter(progressDB, jobID); e == nil {
				pw = w
				defer pw.Close()
				defer func() {
					if retErr != nil {
						pw.SetJobFailed(retErr.Error())
					}
				}()
			}
		}

		// Determine if we're in offline mode (CSV or XLSX) or online mode (DB)
		offlineCSV := cmd.Flags().Changed("data")
		offlineXLSX := cmd.Flags().Changed("xlsx")

		// ── Offline CSV mode ──
		if offlineCSV {
			tables, err := exporter.DetectTablesFromCSV(dataDir)
			if err != nil {
				return err
			}

			var dataTables []*exporter.DataTable
			for _, tbl := range tables {
				dt, err := exporter.ReadCSVTable(dataDir, tbl)
				if err != nil {
					return fmt.Errorf("read %s.%s: %w", tbl.TableSchema, tbl.TableName, err)
				}
				dataTables = append(dataTables, dt)
			}

			exp := exporter.New(nil, exporter.Config{
				OutputDir:         outputDir,
				Format:            cfg.Export.Format,
				CSVDelimiter:      cfg.Export.CSV.Delimiter,
				CSVQuoteChar:      cfg.Export.CSV.QuoteChar,
				CSVNullRep:        cfg.Export.CSV.NullRepresentation,
				CSVHeader:         cfg.Export.CSV.Header,
				CSVLineTerminator: cfg.Export.CSV.LineTerminator,
				DBType:            cfg.DDL.TargetDialect,
			})
			results, err := exp.ExportTablesFromData(dataTables)
			if err != nil {
				return err
			}
			printExportResults(results)
			reportExportToStore(pw, results)
			return nil
		}

		// ── Offline XLSX mode ──
		if offlineXLSX {
			tables, err := exporter.DetectTablesFromXLSX(xlsxPath)
			if err != nil {
				return err
			}

			var dataTables []*exporter.DataTable
			for _, tbl := range tables {
				dt, err := exporter.ReadXLSXTable(xlsxPath, tbl)
				if err != nil {
					return fmt.Errorf("read %s.%s: %w", tbl.TableSchema, tbl.TableName, err)
				}
				dataTables = append(dataTables, dt)
			}

			exp := exporter.New(nil, exporter.Config{
				OutputDir:         outputDir,
				Format:            cfg.Export.Format,
				CSVDelimiter:      cfg.Export.CSV.Delimiter,
				CSVQuoteChar:      cfg.Export.CSV.QuoteChar,
				CSVNullRep:        cfg.Export.CSV.NullRepresentation,
				CSVHeader:         cfg.Export.CSV.Header,
				CSVLineTerminator: cfg.Export.CSV.LineTerminator,
				DBType:            cfg.DDL.TargetDialect,
			})
			results, err := exp.ExportTablesFromData(dataTables)
			if err != nil {
				return err
			}
			printExportResults(results)
			reportExportToStore(pw, results)
			return nil
		}

		// ── Online DB mode ──
		if cfg.Source.Type == "" {
			return fmt.Errorf(`no data source configured.
Use -d <dir> for offline CSV input,
   --xlsx <file> for offline XLSX input,
   or configure source.type and source.dsn in the config file.
Run 'owl-migrate init --scenario export' to generate a proper config.`)
		}

		sm, err := loadSchemaModelForObjects(cfg, extractor.CoreDataObjects())
		if err != nil {
			return err
		}

		db, err := openDB(cfg.Source)
		if err != nil {
			return connFailure("connect", "source", cfg.Source, err)
		}
		defer db.Close()

		pingCtx, pingCancel := context.WithTimeout(context.Background(), connectTimeout(cfg.Source))
		if err := db.PingContext(pingCtx); err != nil {
			pingCancel()
			return connFailure("ping", "source", cfg.Source, err)
		}
		pingCancel()
		fmt.Printf("Connected to %s\n", cfg.Source.Type)

		pkMap := buildPKMap(sm)

		logger := newLogger(cfg)
		defer logger.Sync()

		exp := exporter.New(db, exporter.Config{
			OutputDir:            outputDir,
			Format:               cfg.Export.Format,
			PageSize:             cfg.Export.Batch.PageSize,
			MaxWorkers:           cfg.Export.Parallel.MaxWorkers,
			CSVDelimiter:         cfg.Export.CSV.Delimiter,
			CSVQuoteChar:         cfg.Export.CSV.QuoteChar,
			CSVNullRep:           cfg.Export.CSV.NullRepresentation,
			CSVHeader:            cfg.Export.CSV.Header,
			CSVLineTerminator:    cfg.Export.CSV.LineTerminator,
			CSVEscapeChar:        cfg.Export.CSV.EscapeChar,
			CSVEncoding:          cfg.Export.CSV.Encoding,
			CSVNullOverrides:     cfg.Export.CSV.NullOverrides,
			CSVEmptyStringToNull: cfg.Export.CSV.EmptyStringToNull,
			DBType:               cfg.Source.Type,
			PlaceholderFamily:    placeholderFamilyFor(cfg.Source),
			Filters:              cfg.Export.Filters,
			FiltersCheck:         cfg.Export.FiltersCheck,
			ColumnRenames:        cfg.Export.Columns.Rename,
			Logger:               logger,
		})

		ctx := context.Background()
		if qt := queryTimeout(cfg.Source); qt > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, qt)
			defer cancel()
		}
		tables := filterTables(sm.GetTables(), cfg.Export.Tables.Include)
		tables, err = applyColumnProjection(tables, cfg)
		if err != nil {
			return err
		}
		// 条件 COUNT 门禁：语法/列名/权限错误在这里暴露，不通过不导出。
		if err := exp.ValidateFilters(ctx, tables); err != nil {
			return err
		}
		results, err := exp.ExportTables(ctx, tables, pkMap)
		if err != nil {
			return err
		}
		printExportResults(results)
		reportExportToStore(pw, results)
		// Last, so the summary and the job store are written first: the
		// exit status still has to carry the failure for scripts and CI.
		return exportFailure(results)
	}

	return cmd
}

// exportFailure reports the tables whose export failed, or nil when every
// table succeeded. The command used to exit 0 whatever the per-table
// results were, so a script that only checks the status went on to
// consume an incomplete export.
func exportFailure(results []exporter.TableResult) error {
	var failed []string
	for _, r := range results {
		if r.Error != nil {
			failed = append(failed, fmt.Sprintf("%s.%s", r.Schema, r.Table))
		}
	}
	if len(failed) == 0 {
		return nil
	}
	return fmt.Errorf("%d of %d table(s) failed to export: %s", len(failed), len(results), strings.Join(failed, ", "))
}

func printExportResults(results []exporter.TableResult) {
	totalRows := int64(0)
	for _, r := range results {
		if r.Error != nil {
			fmt.Printf("  FAIL %s.%s: %v\n", r.Schema, r.Table, r.Error)
			continue
		}
		fmt.Printf("  %s.%s → %s (%d rows)\n",
			r.Schema, r.Table, r.OutputFile, r.Rows)
		totalRows += r.Rows
	}
	fmt.Printf("Exported %d rows across %d tables\n", totalRows, len(results))
}

// reportExportToStore writes per-table progress and the final job status to the
// shared store when running as a web worker.
func reportExportToStore(pw *service.ProgressWriter, results []exporter.TableResult) {
	if pw == nil {
		return
	}
	failed := false
	for _, r := range results {
		if r.Error != nil {
			failed = true
			pw.WriteTableError(r.Schema, r.Table, r.Error.Error())
		} else {
			pw.WriteExportComplete(r.Schema, r.Table, r.Rows)
		}
	}
	if failed {
		pw.SetJobFailed("one or more tables failed to export")
	} else {
		pw.SetJobCompleted()
	}
}
