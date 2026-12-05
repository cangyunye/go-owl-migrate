package cmd

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/dbconn"
	"github.com/cangyunye/go-owl-migrate/internal/diff"
	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor/profile"
	"github.com/cangyunye/go-owl-migrate/internal/service"
)

// diffCmd is `owl-migrate diff`: compare the data of two databases of the
// same family and reconcile the differences. source is the left ("基库")
// database, target the right one.
func diffCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "diff",
		Short: "Compare the data of two databases and reconcile the differences",
		Long: `Compare two databases of the same family table by table and record every row
difference in a local SQLite file (diff.db). source = left database ("基库"),
target = right database.

  owl-migrate diff -c diff.yaml                        compare + write reports
  owl-migrate diff -c diff.yaml --resume               continue an interrupted run
  owl-migrate diff show --db <diff.db> [--table S.T]   browse the differences
  owl-migrate diff sync --db <diff.db> --to right      apply differences

Large tables are read in compare-key order with keyset pagination. Every batch
closes a key range (prev, last] and the right side is read over the same
range, so rows inserted or missing on either side cannot shift the two scans
against each other.`,
		RunE: runDiffCompare,
	}

	cmd.Flags().StringVar(&diffTablesFlag, "tables", "", "comma-separated tables to compare (overrides diff.tables.include; schema.table, glob)")
	cmd.Flags().StringVar(&diffWhereFlag, "where", "", `filtered comparison: "PATTERN: where-fragment" entries, comma-separated (applied to both sides); e.g. 'SCOTT.EMP: deptno=20'`)
	cmd.Flags().StringVar(&diffKeysFlag, "keys", "", `compare-key overrides: "SCHEMA.TABLE: col1,col2" entries, ';' separated`)
	cmd.Flags().StringVarP(&diffOutputFlag, "output", "o", "", "run directory for diff.db and the reports (default: diff.output_dir/<timestamp>)")
	cmd.Flags().StringVar(&diffDBFlag, "db", "", "explicit diff.db path (created, or resumed with --resume)")
	cmd.Flags().BoolVar(&diffResumeFlag, "resume", false, "continue an interrupted run (keeps its counters and checkpoint)")
	cmd.Flags().StringVar(&diffReportFlag, "report", "", "comma-separated report formats: json, html, csv, xlsx (overrides diff.report_formats)")
	cmd.Flags().IntVar(&diffWorkersFlag, "workers", 0, "tables compared concurrently (overrides diff.max_workers)")
	cmd.Flags().IntVar(&diffBatchFlag, "batch-size", 0, "keyset batch size (overrides diff.batch_size)")
	cmd.Flags().IntVar(&diffMaxDiffsFlag, "max-diffs", 0, "stored differences per table, 0 = unlimited (default 100000; overrides diff.max_diff_rows_per_table)")
	cmd.Flags().StringVar(&diffSnapshotFlag, "snapshot", "", "consistent: read every table in one repeatable-read transaction (default none)")
	cmd.Flags().BoolVar(&diffReverifyFlag, "reverify", false, "re-read every listed difference after the scan and drop the transient ones")
	cmd.Flags().StringVar(&diffIgnoreFlag, "ignore", "", "comma-separated column patterns excluded from comparison (e.g. updated_at,*.updated_at)")
	cmd.Flags().BoolVar(&diffFailOnDiffFlag, "fail-on-diff", false, "exit with code 3 when any difference is found (for CI)")
	cmd.AddCommand(diffShowCmd(), diffReportCmd(), diffSyncCmd())
	return cmd
}

var (
	diffTablesFlag     string
	diffWhereFlag      string
	diffKeysFlag       string
	diffOutputFlag     string
	diffDBFlag         string
	diffResumeFlag     bool
	diffReportFlag     string
	diffWorkersFlag    int
	diffBatchFlag      int
	diffMaxDiffsFlag   int
	diffSnapshotFlag   string
	diffReverifyFlag   bool
	diffIgnoreFlag     string
	diffFailOnDiffFlag bool
)

// diffSettings are the effective diff options after the flag overrides.
type diffSettings struct {
	OutputDir string
	BatchSize int
	Workers   int
	MaxDiffs  int
	Formats   []string
	Snapshot  string
}

// resolveDiffSettings merges the config section with the CLI overrides and
// fills the defaults the config loader only applies to a present section.
func resolveDiffSettings(cmd *cobra.Command, cfg *config.Config) (diffSettings, error) {
	s := diffSettings{
		OutputDir: cfg.Diff.OutputDir,
		BatchSize: cfg.Diff.BatchSize,
		Workers:   cfg.Diff.MaxWorkers,
		MaxDiffs:  config.DiffDefaultMaxDiffRows,
		Formats:   append([]string(nil), cfg.Diff.ReportFormats...),
		Snapshot:  cfg.Diff.Snapshot,
	}
	if s.OutputDir == "" {
		s.OutputDir = "./output/diff/"
	}
	if s.BatchSize <= 0 {
		s.BatchSize = 2000
	}
	if s.Workers <= 0 {
		s.Workers = 4
	}
	if cfg.Diff.MaxDiffRowsPerTable != nil {
		s.MaxDiffs = *cfg.Diff.MaxDiffRowsPerTable
	}
	if len(s.Formats) == 0 {
		s.Formats = []string{"json", "html"}
	}
	if s.Snapshot == "" {
		s.Snapshot = "none"
	}
	if cmd.Flags().Changed("workers") && diffWorkersFlag > 0 {
		s.Workers = diffWorkersFlag
	}
	if cmd.Flags().Changed("batch-size") && diffBatchFlag > 0 {
		s.BatchSize = diffBatchFlag
	}
	if cmd.Flags().Changed("max-diffs") {
		s.MaxDiffs = max(0, diffMaxDiffsFlag)
	}
	if cmd.Flags().Changed("report") {
		s.Formats = nil
		for _, f := range splitTableList(diffReportFlag) {
			lf := strings.ToLower(f)
			if !config.ValidDiffReportFormats[lf] {
				return s, fmt.Errorf("invalid --report format %q: choose from json, html, csv, xlsx", f)
			}
			s.Formats = append(s.Formats, lf)
		}
	}
	if cmd.Flags().Changed("snapshot") {
		switch strings.ToLower(strings.TrimSpace(diffSnapshotFlag)) {
		case "none", "consistent":
			s.Snapshot = strings.ToLower(strings.TrimSpace(diffSnapshotFlag))
		default:
			return s, fmt.Errorf("invalid --snapshot %q: must be none or consistent", diffSnapshotFlag)
		}
	}
	return s, nil
}

// parseDiffKeys parses --keys: "S.T: a,b; S2.T2: c".
func parseDiffKeys(s string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		i := strings.Index(part, ":")
		if i <= 0 {
			return nil, fmt.Errorf("--keys entry %q must look like SCHEMA.TABLE: col1,col2", part)
		}
		cols := splitTableList(part[i+1:])
		if len(cols) == 0 {
			return nil, fmt.Errorf("--keys entry %q names no column", part)
		}
		out[strings.TrimSpace(part[:i])] = cols
	}
	return out, nil
}

// latestRun is the pointer file kept in the diff output directory so
// `--resume`, `diff show` and `diff sync` can find the most recent run.
type latestRun struct {
	Dir        string `json:"dir"`
	DB         string `json:"db"`
	Status     string `json:"status"`
	FinishedAt string `json:"finished_at"`
}

// resolveDiffDB decides which diff.db to use:
//   - --db given: exactly that file;
//   - --resume without --db/-o: the latest run's database;
//   - -o given: <output>/diff.db;
//   - otherwise a fresh <output_dir>/<timestamp>/diff.db.
//
// An existing database is only reused with --resume.
func resolveDiffDB(cmd *cobra.Command, s diffSettings) (runDir, dbPath string, resume bool, err error) {
	switch {
	case diffDBFlag != "":
		dbPath = diffDBFlag
		runDir = filepath.Dir(diffDBFlag)
	case diffResumeFlag && !cmd.Flags().Changed("output"):
		prev, err := readLatestRun(s.OutputDir)
		if err != nil {
			return "", "", false, err
		}
		runDir, dbPath = prev.Dir, prev.DB
	case cmd.Flags().Changed("output"):
		runDir, dbPath = diffOutputFlag, filepath.Join(diffOutputFlag, "diff.db")
	default:
		runDir = filepath.Join(s.OutputDir, time.Now().Format("20060102-150405"))
		dbPath = filepath.Join(runDir, "diff.db")
	}
	if _, err := os.Stat(dbPath); err == nil && !diffResumeFlag {
		return "", "", false, fmt.Errorf("%s already exists; pass --resume to continue that run or --db/-o for a new one", dbPath)
	}
	return runDir, dbPath, diffResumeFlag, nil
}

// readLatestRun loads the pointer to the most recent run.
func readLatestRun(outputDir string) (*latestRun, error) {
	latest := filepath.Join(outputDir, "latest.json")
	raw, err := os.ReadFile(latest)
	if err != nil {
		return nil, fmt.Errorf("no previous run found under %s (looked for latest.json); pass --db <diff.db>", outputDir)
	}
	var prev latestRun
	if err := json.Unmarshal(raw, &prev); err != nil || prev.DB == "" {
		return nil, fmt.Errorf("%s is not a valid run pointer: %v", latest, err)
	}
	if _, err := os.Stat(prev.DB); err != nil {
		return nil, fmt.Errorf("the latest run points to %s, which no longer exists", prev.DB)
	}
	return &prev, nil
}

// diffEndpointLabel is the password-free identity shown in reports.
func diffEndpointLabel(c config.DBConfig) string {
	label := config.MaskDSN(c.DSN)
	if c.Schema != "" {
		label += " [" + c.Schema + "]"
	}
	return label
}

// openDiffDatabases opens and pings both sides.
func openDiffDatabases(cfg *config.Config) (*sql.DB, *sql.DB, error) {
	leftDB, err := openDB(cfg.Source)
	if err != nil {
		return nil, nil, connFailure("connect", "source (left)", cfg.Source, err)
	}
	rightDB, err := openDB(cfg.Target)
	if err != nil {
		leftDB.Close()
		return nil, nil, connFailure("connect", "target (right)", cfg.Target, err)
	}
	for _, side := range []struct {
		name string
		c    config.DBConfig
		db   *sql.DB
	}{{"source (left)", cfg.Source, leftDB}, {"target (right)", cfg.Target, rightDB}} {
		ctx, cancel := context.WithTimeout(context.Background(), connectTimeout(side.c))
		err := side.db.PingContext(ctx)
		cancel()
		if err != nil {
			leftDB.Close()
			rightDB.Close()
			return nil, nil, connFailure("ping", side.name, side.c, err)
		}
	}
	return leftDB, rightDB, nil
}

// checkDiffConfig validates that the config describes two comparable
// databases: both configured and of the same wire family.
func checkDiffConfig(cfg *config.Config) error {
	if strings.TrimSpace(cfg.Source.Type) == "" || strings.TrimSpace(cfg.Source.DSN) == "" ||
		strings.TrimSpace(cfg.Target.Type) == "" || strings.TrimSpace(cfg.Target.DSN) == "" {
		return fmt.Errorf("diff needs both databases: set source (left) and target (right) type + dsn in the config, e.g.\n" +
			"  metadata: {type: database}\n  source: {type: mysql, dsn: <left dsn>, schema: app}\n  target: {type: mysql, dsn: <right dsn>, schema: app}")
	}
	if err := diff.ValidatePair(cfg.Source.Type, cfg.Source.DSN, cfg.Target.Type, cfg.Target.DSN); err != nil {
		return err
	}
	// The structure is read schema by schema: every side needs one.
	for _, side := range []struct {
		name string
		c    *config.DBConfig
	}{{"source", &cfg.Source}, {"target", &cfg.Target}} {
		schema, err := diff.SchemaOf(side.name, side.c.Type, side.c.DSN, side.c.Schema)
		if err != nil {
			return err
		}
		side.c.Schema = schema
	}
	return nil
}

// diffEndpoints builds the two comparison endpoints over open connections.
func diffEndpoints(cfg *config.Config, leftDB, rightDB *sql.DB) (*diff.Endpoint, *diff.Endpoint, error) {
	left, err := diff.NewEndpoint(diff.Left, cfg.Source.Type, cfg.Source.Schema, leftDB, placeholderFamilyFor(cfg.Source))
	if err != nil {
		return nil, nil, err
	}
	right, err := diff.NewEndpoint(diff.Right, cfg.Target.Type, cfg.Target.Schema, rightDB, placeholderFamilyFor(cfg.Target))
	if err != nil {
		return nil, nil, err
	}
	return left, right, nil
}

// diffProfileOverride resolves the optional metadata.profile override.
func diffProfileOverride(path string) (*profile.Profile, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read metadata.profile %q: %w", path, err)
	}
	draft, err := profile.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse metadata.profile %q: %w", path, err)
	}
	resolved, err := extractor.Profiles().ResolveDraft(draft)
	if err != nil {
		return nil, fmt.Errorf("resolve metadata.profile %q: %w", path, err)
	}
	if err := profile.Validate(resolved); err != nil {
		return nil, err
	}
	return resolved, nil
}

// extractDiffModel extracts the table structure of one side over the
// already-open data connection. Foreign keys are wanted (they order the
// sync); a database whose FK dictionary query fails gets a second attempt
// without them — the sync then runs unordered and says so.
func extractDiffModel(ctx context.Context, db *sql.DB, c config.DBConfig, prof *profile.Profile) (*md.SchemaModel, error) {
	full := md.ObjectSet{"tables": true, "columns": true, "primary_keys": true, "indexes": true, "foreign_keys": true}
	opts := extractor.ExtractOptions{Logger: extractorLogger(), ProfileOverride: prof}
	sm, err := extractor.ExtractWithOptions(ctx, db, dbconn.MetadataSourceType(c), c.Schema,
		extractor.ExtractOptions{Objects: full, Logger: opts.Logger, ProfileOverride: prof})
	if err == nil {
		return sm, nil
	}
	core := md.ObjectSet{"tables": true, "columns": true, "primary_keys": true, "indexes": true}
	sm, err2 := extractor.ExtractWithOptions(ctx, db, dbconn.MetadataSourceType(c), c.Schema,
		extractor.ExtractOptions{Objects: core, Logger: opts.Logger, ProfileOverride: prof})
	if err2 != nil {
		return nil, fmt.Errorf("extract metadata from %s: %w", c.Type, err2)
	}
	fmt.Fprintf(os.Stderr, "[diff] %s: foreign key metadata unavailable (%v); sync will not order tables by foreign keys\n", c.Type, err)
	return sm, nil
}

// buildDiffPlan extracts both structures and pairs the tables.
func buildDiffPlan(ctx context.Context, leftDB, rightDB *sql.DB, cfg *config.Config, left, right *diff.Endpoint) ([]diff.TablePlan, error) {
	prof, err := diffProfileOverride(cfg.Metadata.Profile)
	if err != nil {
		return nil, err
	}
	leftModel, err := extractDiffModel(ctx, leftDB, cfg.Source, prof)
	if err != nil {
		return nil, err
	}
	rightModel, err := extractDiffModel(ctx, rightDB, cfg.Target, prof)
	if err != nil {
		return nil, err
	}
	return diff.BuildPlan(leftModel, rightModel, cfg.Diff.Tables.Include, diff.PlanOptions{
		Keys:          cfg.Diff.Keys,
		IgnoreColumns: cfg.Diff.IgnoreColumns,
		SchemaMapping: cfg.Diff.SchemaMapping,
		Left:          left.Mapper,
		Right:         right.Mapper,
	})
}

func runDiffCompare(cmd *cobra.Command, _ []string) (retErr error) {
	cfg, err := loadConfigFile(false)
	if err != nil {
		return err
	}
	if err := checkDiffConfig(cfg); err != nil {
		return err
	}
	s, err := resolveDiffSettings(cmd, cfg)
	if err != nil {
		return err
	}
	if include := splitTableList(diffTablesFlag); len(include) > 0 {
		cfg.Diff.Tables.Include = include
	}
	if cmd.Flags().Changed("where") {
		w, err := splitWhereList(diffWhereFlag)
		if err != nil {
			return err
		}
		cfg.Diff.Filters = w
	}
	if cmd.Flags().Changed("keys") {
		keys, err := parseDiffKeys(diffKeysFlag)
		if err != nil {
			return err
		}
		cfg.Diff.Keys = keys
	}
	if cmd.Flags().Changed("ignore") {
		cfg.Diff.IgnoreColumns = splitTableList(diffIgnoreFlag)
	}
	if cmd.Flags().Changed("reverify") {
		cfg.Diff.Reverify = diffReverifyFlag
	}
	runDir, dbPath, resume, err := resolveDiffDB(cmd, s)
	if err != nil {
		return err
	}

	var pw *service.ProgressWriter
	if progressDB != "" && jobID != "" {
		if w, e := service.NewProgressWriter(progressDB, jobID); e == nil {
			pw = w
			defer pw.Close()
			defer func() {
				if retErr != nil {
					_ = pw.SetJobFailed(retErr.Error())
				}
			}()
			_ = pw.WriteStage("diff")
		}
	}

	leftDB, rightDB, err := openDiffDatabases(cfg)
	if err != nil {
		return err
	}
	defer leftDB.Close()
	defer rightDB.Close()
	left, right, err := diffEndpoints(cfg, leftDB, rightDB)
	if err != nil {
		return err
	}
	leftLabel, rightLabel := diffEndpointLabel(cfg.Source), diffEndpointLabel(cfg.Target)
	fmt.Printf("Left (基库):  %s\nRight:        %s\n", leftLabel, rightLabel)

	ctx := context.Background()
	plan, err := buildDiffPlan(ctx, leftDB, rightDB, cfg, left, right)
	if err != nil {
		return err
	}
	rowLevel := 0
	for i := range plan {
		if !plan[i].NoDataCompare {
			rowLevel++
		}
	}
	fmt.Printf("Planned %d tables: %d compared row by row, %d structure-only (missing on one side or no usable key)\n",
		len(plan), rowLevel, len(plan)-rowLevel)

	store, err := diff.OpenStore(dbPath)
	if err != nil {
		return err
	}
	defer store.Close()

	var progressMu sync.Mutex
	engine := diff.NewEngine(diff.Config{
		BatchSize:           s.BatchSize,
		MaxWorkers:          s.Workers,
		MaxDiffRowsPerTable: s.MaxDiffs,
		QueryTimeout:        queryTimeout(cfg.Source),
		Snapshot:            s.Snapshot,
		Reverify:            cfg.Diff.Reverify,
		Normalize: diff.NormalizeOptions{
			TimePrecision:  cfg.Diff.Normalize.TimePrecision,
			TrimCharSpaces: cfg.Diff.Normalize.TrimCharSpaces,
			JSONSemantic:   cfg.Diff.Normalize.JSONSemantic,
			FloatEpsilon:   cfg.Diff.Normalize.FloatEpsilon,
		},
		IgnoreColumns: cfg.Diff.IgnoreColumns,
		Filters:       cfg.Diff.Filters,
		Progress: func(ev diff.ProgressEvent) {
			progressMu.Lock()
			defer progressMu.Unlock()
			if ev.Stage == "done" {
				if pw != nil {
					schema, table, _ := strings.Cut(ev.TableKey, ".")
					_ = pw.WriteDiffComplete(schema, table, ev.LeftRows, ev.RightRows, ev.Diffs)
				}
				fmt.Printf("  ✓ %s: %d ↔ %d rows, %d differences\n", ev.TableKey, ev.LeftRows, ev.RightRows, ev.Diffs)
				return
			}
			fmt.Printf("  ↳ %s: %d ↔ %d rows, %d differences (%d batches)…\n",
				ev.TableKey, ev.LeftRows, ev.RightRows, ev.Diffs, ev.Batches)
		},
	}, store)
	started := time.Now()
	_, cmpErr := engine.CompareAll(ctx, left, right, plan, resume)

	rep, err := diff.FinalizeReport(ctx, store, left.Info(leftLabel), right.Info(rightLabel), nil, started)
	if err != nil {
		return err
	}
	var written []string
	for _, f := range s.Formats {
		paths, err := diff.WriteReport(ctx, store, runDir, f)
		if err != nil {
			return fmt.Errorf("write %s report: %w", f, err)
		}
		written = append(written, paths...)
	}
	// The "latest run" pointer belongs to the default output directory only: a
	// run started with -o/--db is addressed by that path, and one a web job
	// runs writes into the job's own directory.
	if !cmd.Flags().Changed("output") && diffDBFlag == "" {
		if raw, err := json.MarshalIndent(latestRun{Dir: runDir, DB: dbPath, Status: rep.Status,
			FinishedAt: time.Now().Format(time.RFC3339)}, "", "  "); err == nil {
			if err := os.MkdirAll(s.OutputDir, 0o755); err == nil {
				_ = os.WriteFile(filepath.Join(s.OutputDir, "latest.json"), raw, 0o644)
			}
		}
	}

	fmt.Println()
	printDiffTables(os.Stdout, rep.Tables)
	fmt.Printf("\n%d tables: %d equal, %d with data differences, %d structure-only differences, %d without a usable key, %d failed\n",
		rep.Totals.Tables, rep.Totals.Equal, rep.Totals.Different+rep.Totals.OnlyLeft+rep.Totals.OnlyRight,
		rep.Totals.SchemaDiff, rep.Totals.NoKey, rep.Totals.Failed)
	fmt.Printf("Reports:   %s\nDiff DB:   %s\n", strings.Join(written, ", "), dbPath)
	fmt.Printf("Browse:    owl-migrate diff show --db %s [--table S.T]\n", dbPath)
	fmt.Printf("Sync:      owl-migrate diff sync --db %s -c <config> --to right|left|merge [--dry-run]\n", dbPath)

	if cmpErr != nil {
		if errors.Is(cmpErr, context.Canceled) {
			return fmt.Errorf("compare interrupted; resume with: owl-migrate diff -c <config> --resume")
		}
		return fmt.Errorf("compare finished with failures (see the table list above); resume/retry with --resume")
	}
	if pw != nil {
		_ = pw.SetJobCompleted()
	}
	if diffFailOnDiffFlag && rep.Status != "EQUAL" {
		os.Exit(3)
	}
	return nil
}

// printDiffTables renders the table outcomes as an aligned text table.
func printDiffTables(w io.Writer, tables []diff.TableSummary) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "STATUS\tTABLE\tCOMPARE KEY\tLEFT ROWS\tRIGHT ROWS\tMATCHED\tONLY LEFT\tONLY RIGHT\tMODIFIED\t")
	for i := range tables {
		t := &tables[i]
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t\n",
			t.Status, t.TableKey, strings.Join(t.KeyColumns, ","), t.LeftRows, t.RightRows,
			t.Matched, t.OnlyLeft, t.OnlyRight, t.Modified)
		for _, is := range t.SchemaIssues {
			if is.Severity == "error" || is.Severity == "warn" {
				fmt.Fprintf(tw, "  \t· %s %s\t\t\t\t\t\t\t\t\n", is.Kind, is.Message)
			}
		}
		for _, warn := range t.Warnings {
			fmt.Fprintf(tw, "  \t· %s\t\t\t\t\t\t\t\t\n", warn)
		}
		if t.Error != "" {
			fmt.Fprintf(tw, "  \t· error: %s\t\t\t\t\t\t\t\t\n", t.Error)
		}
	}
	tw.Flush()
}

// ── owl-migrate diff show ──

var (
	showTable  string
	showTypes  string
	showStatus string
	showQuery  string
	showLimit  int
	showOffset int
)

func diffShowCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show",
		Short: "List the tables or the row differences recorded in a diff.db",
		RunE: func(cmd *cobra.Command, _ []string) error {
			dbPath, err := resolveExistingDiffDB()
			if err != nil {
				return err
			}
			store, err := diff.OpenStore(dbPath)
			if err != nil {
				return err
			}
			defer store.Close()
			ctx := context.Background()
			rep, err := diff.LoadReport(ctx, store)
			if err != nil {
				return err
			}
			if showTable == "" {
				fmt.Printf("%s · status %s · %s ↔ %s\n", rep.GeneratedAt, rep.Status, rep.Left.Label, rep.Right.Label)
				printDiffTables(os.Stdout, rep.Tables)
				return nil
			}
			q := diff.RowQuery{TableKey: showTable, SyncStatus: showStatus, Q: showQuery, Offset: showOffset, Limit: showLimit}
			for _, t := range splitTableList(showTypes) {
				q.Types = append(q.Types, diff.DiffType(strings.ToUpper(t)))
			}
			rows, total, err := store.QueryRows(ctx, q)
			if err != nil {
				return err
			}
			fmt.Printf("%s: %d differences stored, showing %d-%d (type: %s)\n",
				showTable, total, showOffset+1, showOffset+len(rows), strings.Join(qTypeNames(q.Types), ","))
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tTYPE\tKEY\tDIFF COLUMNS\tLEFT\tRIGHT\tSYNC")
			for _, r := range rows {
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t\n", r.ID, r.DiffType, r.KeyJSON,
					strings.Join(r.DiffCols, ","), previewText(r.Left), previewText(r.Right), r.SyncStatus)
			}
			tw.Flush()
			return nil
		},
	}
	cmd.Flags().StringVar(&diffDBFlag, "db", "", "diff.db of a compare run (default: the latest run)")
	cmd.Flags().StringVar(&showTable, "table", "", "table key S.T: list its row differences")
	cmd.Flags().StringVar(&showTypes, "type", "", "comma-separated ONLY_LEFT,ONLY_RIGHT,MODIFIED")
	cmd.Flags().StringVar(&showStatus, "sync-status", "", "only rows in this sync status (PENDING, SYNCED, NOOP, SKIPPED, CONFLICT, FAILED)")
	cmd.Flags().StringVar(&showQuery, "q", "", "substring search over keys and stored values")
	cmd.Flags().IntVar(&showLimit, "limit", 50, "rows per page")
	cmd.Flags().IntVar(&showOffset, "offset", 0, "page offset")
	return cmd
}

// resolveExistingDiffDB returns --db or the latest run's database.
func resolveExistingDiffDB() (string, error) {
	if diffDBFlag != "" {
		if _, err := os.Stat(diffDBFlag); err != nil {
			return "", fmt.Errorf("--db %s: %w", diffDBFlag, err)
		}
		return diffDBFlag, nil
	}
	out := "./output/diff/"
	if cfg, err := config.Load(cfgFile); err == nil && cfg.Diff.OutputDir != "" {
		out = cfg.Diff.OutputDir
	}
	prev, err := readLatestRun(out)
	if err != nil {
		return "", err
	}
	return prev.DB, nil
}

func qTypeNames(types []diff.DiffType) []string {
	if len(types) == 0 {
		return []string{"all"}
	}
	out := make([]string, len(types))
	for i, t := range types {
		out[i] = string(t)
	}
	return out
}

// previewText renders a stored row preview as one line.
func previewText(m map[string]any) string {
	if len(m) == 0 {
		return "—"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := m[k]
		if v == nil {
			parts = append(parts, k+"=NULL")
			continue
		}
		text := fmt.Sprint(v)
		if len(text) > 60 {
			text = text[:60] + "…"
		}
		parts = append(parts, k+"="+text)
	}
	return strings.Join(parts, " ")
}

// ── owl-migrate diff report ──

func diffReportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "report",
		Short: "Re-export the reports of a compare run from its diff.db",
		RunE: func(cmd *cobra.Command, _ []string) error {
			dbPath, err := resolveExistingDiffDB()
			if err != nil {
				return err
			}
			store, err := diff.OpenStore(dbPath)
			if err != nil {
				return err
			}
			defer store.Close()
			out := diffOutputFlag
			if out == "" {
				out = filepath.Dir(dbPath)
			}
			for _, f := range splitTableList(diffReportFlag) {
				lf := strings.ToLower(f)
				if !config.ValidDiffReportFormats[lf] {
					return fmt.Errorf("invalid --report format %q: choose from json, html, csv, xlsx", f)
				}
				paths, err := diff.WriteReport(context.Background(), store, out, lf)
				if err != nil {
					return err
				}
				for _, p := range paths {
					fmt.Println(p)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&diffDBFlag, "db", "", "diff.db of a compare run (default: the latest run)")
	cmd.Flags().StringVarP(&diffOutputFlag, "output", "o", "", "output directory (default: next to diff.db)")
	cmd.Flags().StringVar(&diffReportFlag, "report", "json,html", "comma-separated formats: json, html, csv, xlsx")
	return cmd
}

// ── owl-migrate diff sync ──

var (
	syncToFlag             string
	syncTablesFlag         string
	syncTypesFlag          string
	syncRowsFlag           string
	syncDirectionsFlag     string
	syncSelectionFlag      string
	syncRollbackDirFlag    string
	syncConflictFlag       string
	syncNewerColFlag       string
	syncAllowDeleteFlag    bool
	syncDryRunFlag         bool
	syncSQLOutFlag         string
	syncBatchFlag          int
	syncOnErrorFlag        string
	syncNoRecheckFlag      bool
	syncNoBackupFlag       bool
	syncDisableConstraints bool
	syncDisableTriggers    bool
	syncYesFlag            bool
)

func diffSyncCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Apply recorded differences to one database (or merge both), guarded by a pre-image recheck",
		Long: `Apply the differences recorded by a compare run. Which statement a difference
needs follows from the direction:

  --to right (l2r): the right database is made equal to the left one
                    only-left → INSERT into right · only-right → DELETE on right
                    modified → UPDATE right with the left values
  --to left  (r2l): the mirror image
  --to merge : insert what each side is missing; modified rows follow
                --conflict (left | right | newer with --newer-col); never deletes

Every value is read back from the source database at sync time, and a
destination row that changed or vanished since the compare is reported as
CONFLICT instead of being overwritten. Deletes need --allow-delete. The undo
of everything applied is written to rollback_<side>_<timestamp>.sql next to
the diff database, one file per destination side, in the reverse of the
application order so it runs top to bottom. --sql-out writes reviewable SQL
scripts (sync_<direction>_<timestamp>.sql and their undo) instead of
executing.`,
		RunE: runDiffSync,
	}
	cmd.Flags().StringVar(&diffDBFlag, "db", "", "diff.db of a compare run (default: the latest run)")
	cmd.Flags().StringVar(&syncToFlag, "to", "", "where to apply: right, left or merge (required)")
	cmd.Flags().StringVar(&syncTablesFlag, "tables", "", "comma-separated table keys to limit the sync to (default: every table)")
	cmd.Flags().StringVar(&syncTypesFlag, "types", "", "comma-separated ONLY_LEFT,ONLY_RIGHT,MODIFIED to limit the sync to")
	cmd.Flags().StringVar(&syncRowsFlag, "rows", "", `individual differences: "S.T: id,id; S2.T2: id" (ids from 'diff show')`)
	cmd.Flags().StringVar(&syncDirectionsFlag, "directions", "", `per-table direction override for a mixed sync: "S.T: l2r; S2.T2: r2l"`)
	cmd.Flags().StringVar(&syncSelectionFlag, "selection", "", "JSON file naming what to apply (what owl-migrate serve writes for a sync started from the web); replaces --tables/--types/--rows/--directions")
	cmd.Flags().StringVar(&syncRollbackDirFlag, "rollback-dir", "", "directory for rollback_<side>_<timestamp>.sql (default: next to the diff database)")
	cmd.Flags().StringVar(&syncConflictFlag, "conflict", "left", "merge policy for modified rows: left | right | newer")
	cmd.Flags().StringVar(&syncNewerColFlag, "newer-col", "", "merge --conflict newer: the column whose later value wins")
	cmd.Flags().BoolVar(&syncAllowDeleteFlag, "allow-delete", false, "permit DELETE statements (off by default)")
	cmd.Flags().BoolVar(&syncDryRunFlag, "dry-run", false, "only show what would be applied")
	cmd.Flags().StringVar(&syncSQLOutFlag, "sql-out", "", "write SQL scripts (and their rollback) into this directory instead of executing")
	cmd.Flags().IntVar(&syncBatchFlag, "batch", 0, "statements per transaction (overrides diff.sync.batch_size)")
	cmd.Flags().StringVar(&syncOnErrorFlag, "on-error", "", "stop (default) or skip_row")
	cmd.Flags().BoolVar(&syncNoRecheckFlag, "no-recheck", false, "skip the pre-image recheck before UPDATE/DELETE (not recommended)")
	cmd.Flags().BoolVar(&syncNoBackupFlag, "no-backup", false, "do not write rollback SQL")
	cmd.Flags().BoolVar(&syncDisableConstraints, "disable-constraints", false, "relax foreign keys on the destination for the sync")
	cmd.Flags().BoolVar(&syncDisableTriggers, "disable-triggers", false, "disable triggers on the destination for the sync")
	cmd.Flags().BoolVar(&syncYesFlag, "yes", false, "skip the confirmation prompt")
	_ = cmd.MarkFlagFilename("db", "db", "sqlite")
	return cmd
}

// parseSyncRows parses --rows: "S.T: 1,2,3; S2.T2: 4".
func parseSyncRows(s string) (map[string][]int64, error) {
	out := map[string][]int64{}
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		i := strings.Index(part, ":")
		if i <= 0 {
			return nil, fmt.Errorf("--rows entry %q must look like SCHEMA.TABLE: 1,2,3", part)
		}
		for _, id := range splitTableList(part[i+1:]) {
			n, err := strconv.ParseInt(id, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("--rows entry %q: %q is not a row id", part, id)
			}
			out[strings.TrimSpace(part[:i])] = append(out[strings.TrimSpace(part[:i])], n)
		}
	}
	return out, nil
}

// parseSyncDirections parses --directions: "S.T: l2r; S2.T2: r2l".
func parseSyncDirections(s string) (map[string]diff.Direction, error) {
	out := map[string]diff.Direction{}
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		table, dir, ok := strings.Cut(part, ":")
		switch d := diff.Direction(strings.ToLower(strings.TrimSpace(dir))); {
		case !ok || strings.TrimSpace(table) == "":
			return nil, fmt.Errorf("--directions entry %q must look like SCHEMA.TABLE: l2r", part)
		case d != diff.L2R && d != diff.R2L:
			return nil, fmt.Errorf("--directions entry %q: direction must be l2r or r2l", part)
		default:
			out[strings.TrimSpace(table)] = d
		}
	}
	return out, nil
}

func runDiffSync(cmd *cobra.Command, _ []string) (retErr error) {
	if cmd.Flags().Changed("to") == false && syncToFlag == "" {
		return fmt.Errorf("--to right|left|merge is required")
	}
	var dir diff.Direction
	switch strings.ToLower(strings.TrimSpace(syncToFlag)) {
	case "right", "l2r":
		dir = diff.L2R
	case "left", "r2l":
		dir = diff.R2L
	case "merge":
		dir = diff.Merge
	default:
		return fmt.Errorf("invalid --to %q: choose right, left or merge", syncToFlag)
	}
	dbPath, err := resolveExistingDiffDB()
	if err != nil {
		return err
	}
	cfg, err := loadConfigFile(false)
	if err != nil {
		return err
	}
	if err := checkDiffConfig(cfg); err != nil {
		return err
	}
	if dir == diff.Merge && strings.EqualFold(syncConflictFlag, "newer") && syncNewerColFlag == "" {
		return fmt.Errorf("--conflict newer needs --newer-col <column>")
	}
	store, err := diff.OpenStore(dbPath)
	if err != nil {
		return err
	}
	defer store.Close()
	sel, err := buildSyncSelection(store, parseDiffTypes(syncTypesFlag))
	if err != nil {
		return err
	}
	ctx := context.Background()
	req := &diff.SyncRequest{
		Store: store, Direction: dir, Selection: sel,
		Conflict:    strings.ToLower(strings.TrimSpace(syncConflictFlag)),
		NewerColumn: syncNewerColFlag,
	}
	if dir != diff.Merge {
		req.Conflict = ""
	}
	batch := cfg.Diff.Sync.BatchSize
	if cmd.Flags().Changed("batch") && syncBatchFlag > 0 {
		batch = syncBatchFlag
	}
	onError := cfg.Diff.Sync.OnError
	if cmd.Flags().Changed("on-error") {
		onError = strings.ToLower(strings.TrimSpace(syncOnErrorFlag))
	}
	if onError != "" && onError != "stop" && onError != "skip_row" {
		return fmt.Errorf("invalid --on-error %q: must be stop or skip_row", syncOnErrorFlag)
	}
	req.Config = diff.SyncConfig{
		AllowDelete:        syncAllowDeleteFlag || cfg.Diff.Sync.AllowDelete,
		NoRecheck:          syncNoRecheckFlag || cfg.Diff.Sync.NoRecheck,
		NoBackup:           syncNoBackupFlag || cfg.Diff.Sync.NoBackup,
		BatchSize:          batch,
		OnError:            onError,
		DisableConstraints: syncDisableConstraints || cfg.Diff.Sync.DisableConstraints,
		DisableTriggers:    syncDisableTriggers || cfg.Diff.Sync.DisableTriggers,
	}
	req.DryRun = syncDryRunFlag
	req.SQLOut = strings.TrimSpace(syncSQLOutFlag)
	switch {
	case req.SQLOut != "":
	case syncRollbackDirFlag != "":
		req.BackupDir = syncRollbackDirFlag
	default:
		req.BackupDir = filepath.Dir(dbPath)
	}
	// A SQL script needs the databases too: every value is read back from the
	// source and the destination's current rows decide NOOP/CONFLICT lines.
	// Only a dry run works from the diff database alone.
	if !req.DryRun {
		leftDB, rightDB, err := openDiffDatabases(cfg)
		if err != nil {
			return err
		}
		defer leftDB.Close()
		defer rightDB.Close()
		left, right, err := diffEndpoints(cfg, leftDB, rightDB)
		if err != nil {
			return err
		}
		req.Left, req.Right = left, right
	}

	// Plan first: the confirmation shows exact counts.
	plan, _, err := diff.PlanSync(ctx, req)
	if err != nil {
		return err
	}
	if plan.Selected == 0 && plan.SkippedDeletes == 0 {
		fmt.Println("Nothing to sync: the selection holds no pending differences.")
		return nil
	}
	printSyncPlan(os.Stdout, plan, dir)
	if req.DryRun {
		return nil
	}
	if req.SQLOut == "" && !syncYesFlag && !confirmPrompt(fmt.Sprintf("Apply to the %s database(s)? [y/N] ", dir)) {
		fmt.Println("Aborted.")
		return nil
	}

	var pw *service.ProgressWriter
	if progressDB != "" && jobID != "" {
		if w, e := service.NewProgressWriter(progressDB, jobID); e == nil {
			pw = w
			defer pw.Close()
			defer func() {
				if retErr != nil {
					_ = pw.SetJobFailed(retErr.Error())
				}
			}()
			_ = pw.WriteStage("diff-sync")
		}
	}
	var mu sync.Mutex
	req.Config.Progress = func(ev diff.SyncEvent) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Printf("  ↳ %s %s (%s): %d/%d applied %d, conflicts %d, failed %d\n",
			ev.TableKey, ev.Op, ev.Direction, ev.Done, ev.Total, ev.Applied, ev.Conflicts, ev.Failed)
		if pw != nil {
			_ = pw.WriteStage(fmt.Sprintf("diff-sync %s %s %d/%d", ev.TableKey, ev.Op, ev.Done, ev.Total))
		}
	}
	started := time.Now()
	res, err := diff.RunSync(ctx, req)
	if res != nil {
		printSyncResult(os.Stdout, res)
	}
	if err != nil {
		return fmt.Errorf("sync stopped: %w", err)
	}
	if res.Conflicts > 0 {
		printConflicts(os.Stdout, store, res)
	}
	if pw != nil {
		if res.Failed > 0 {
			_ = pw.SetJobCompletedWithErrors(fmt.Sprintf("%d statements failed", res.Failed))
		} else {
			_ = pw.SetJobCompleted()
		}
	}
	if res.Failed > 0 {
		return fmt.Errorf("%d statements failed; see the table above and the sync_status of the rows ('diff show --sync-status FAILED')", res.Failed)
	}
	fmt.Printf("Done in %s. Re-run the compare to verify: owl-migrate diff -c <config>\n", time.Since(started).Round(time.Millisecond))
	return nil
}

// buildSyncSelection resolves the selection flags. No scoping flag at all
// means every stored difference.
func buildSyncSelection(store *diff.Store, types []diff.DiffType) (diff.SyncSelection, error) {
	if file := strings.TrimSpace(syncSelectionFlag); file != "" {
		return readSyncSelection(file)
	}
	rows, err := parseSyncRows(syncRowsFlag)
	if err != nil {
		return diff.SyncSelection{}, err
	}
	dirs, err := parseSyncDirections(syncDirectionsFlag)
	if err != nil {
		return diff.SyncSelection{}, err
	}
	tables := splitTableList(syncTablesFlag)
	if len(tables) == 0 && len(rows) == 0 && len(dirs) == 0 {
		if len(types) == 0 {
			return diff.SyncSelection{All: true}, nil
		}
		// A type filter over every table needs the table list of the run.
		list, err := store.ListTables(context.Background())
		if err != nil {
			return diff.SyncSelection{}, err
		}
		sel := diff.SyncSelection{}
		for i := range list {
			sel.Tables = append(sel.Tables, diff.TableScope{Table: list[i].TableKey, Types: types})
		}
		return sel, nil
	}
	for t := range rows {
		tables = append(tables, t)
	}
	for t := range dirs {
		tables = append(tables, t)
	}
	sort.Strings(tables)
	sel := diff.SyncSelection{}
	for _, t := range dedupe(tables) {
		sel.Tables = append(sel.Tables, diff.TableScope{Table: t, Types: types, RowIDs: rows[t], Direction: dirs[t]})
	}
	return sel, nil
}

// readSyncSelection loads the selection a previous tool wrote: the JSON of a
// diff.SyncSelection. It replaces the scoping flags.
func readSyncSelection(file string) (diff.SyncSelection, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return diff.SyncSelection{}, fmt.Errorf("read selection %s: %w", file, err)
	}
	var sel diff.SyncSelection
	if err := json.Unmarshal(raw, &sel); err != nil {
		return diff.SyncSelection{}, fmt.Errorf("selection %s is not a sync selection: %w", file, err)
	}
	if !sel.All && len(sel.Tables) == 0 {
		return diff.SyncSelection{}, fmt.Errorf("selection %s names neither tables nor all", file)
	}
	for i := range sel.Tables {
		if strings.TrimSpace(sel.Tables[i].Table) == "" {
			return diff.SyncSelection{}, fmt.Errorf("selection %s: tables[%d] has no table", file, i)
		}
	}
	return sel, nil
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := in[:0]
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func parseDiffTypes(s string) []diff.DiffType {
	var out []diff.DiffType
	for _, t := range splitTableList(s) {
		out = append(out, diff.DiffType(strings.ToUpper(t)))
	}
	return out
}

// printSyncPlan shows what a request resolves to.
func printSyncPlan(w io.Writer, plan *diff.SyncPlan, dir diff.Direction) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "TABLE\tDIRECTION\tINSERTS\tUPDATES\tDELETES\tDELETES REFUSED (allow_delete off)\t\n")
	for i := range plan.Tables {
		t := &plan.Tables[i]
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t\n", t.TableKey, t.Direction, t.Inserts, t.Updates, t.Deletes, t.SkippedDeletes)
		for _, n := range t.Notices {
			fmt.Fprintf(tw, "  \t· %s\t\t\t\t\t\t\n", n)
		}
	}
	fmt.Fprintf(tw, "TOTAL\t%s\t%d\t%d\t%d\t%d\t\n", dir, plan.Inserts, plan.Updates, plan.Deletes, plan.SkippedDeletes)
	tw.Flush()
}

// printSyncResult shows what really happened.
func printSyncResult(w io.Writer, res *diff.SyncResult) {
	fmt.Println()
	if res.SQLOnly {
		fmt.Printf("SQL scripts written (nothing executed):\n")
		for _, f := range res.SQLFiles {
			fmt.Printf("  %s\n", f)
		}
		for _, f := range res.RollbackFiles {
			fmt.Printf("  %s\n", f)
		}
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TABLE\tDIRECTION\tINSERTS\tUPDATES\tDELETES\tNOOPS\tCONFLICTS\tFAILED\t")
	for i := range res.Tables {
		r := &res.Tables[i]
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t\n", r.TableKey, r.Direction,
			r.Applied.Inserts, r.Applied.Updates, r.Applied.Deletes, r.Noops, r.Conflicts, r.Failed)
		if r.Error != "" {
			fmt.Fprintf(tw, "  \t· error: %s\t\t\t\t\t\t\t\n", r.Error)
		}
	}
	fmt.Fprintf(tw, "TOTAL\t\t%d\t%d\t%d\t%d\t%d\t%d\t\n", res.Applied.Inserts, res.Applied.Updates, res.Applied.Deletes,
		res.Noops, res.Conflicts, res.Failed)
	tw.Flush()
	for _, f := range res.RollbackFiles {
		fmt.Printf("Rollback:  %s\n", f)
	}
}

// printConflicts lists the rows the recheck refused to overwrite.
func printConflicts(w io.Writer, store *diff.Store, res *diff.SyncResult) {
	fmt.Printf("\nConflicts (nothing was overwritten; compare again after reviewing):\n")
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "  TABLE\tROW ID\tKEY\tREASON\t")
	shown := 0
	for _, r := range res.Tables {
		if r.Conflicts == 0 {
			continue
		}
		_ = store.EachRow(context.Background(), r.TableKey, nil, func(rd diff.RowDiff) error {
			if rd.SyncStatus != diff.SyncConflict || shown >= 50 {
				return nil
			}
			shown++
			fmt.Fprintf(tw, "  %s\t%d\t%s\t%s\t\n", rd.TableKey, rd.ID, truncateSyncText(rd.KeyJSON, 60), rd.SyncError)
			return nil
		})
	}
	tw.Flush()
	if res.Conflicts > int64(shown) {
		fmt.Printf("  … %d more: owl-migrate diff show --sync-status CONFLICT\n", res.Conflicts-int64(shown))
	}
}

func truncateSyncText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// confirmPrompt asks a yes/no question on the terminal. Without a terminal
// (web worker, piped input) only an explicit --yes proceeds.
func confirmPrompt(prompt string) bool {
	if st, err := os.Stdin.Stat(); err != nil || st.Mode()&os.ModeCharDevice == 0 {
		fmt.Fprintln(os.Stderr, "No terminal for the confirmation prompt; re-run with --yes to proceed.")
		return false
	}
	fmt.Print(prompt)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}
