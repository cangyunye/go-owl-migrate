# CLI Commands

Version: `0.8.1`

## Global Flags

```
-c, --config string   Config file path (default "./migrate.yaml")
    --log-level       Override log level (debug/info/warn/error)
    --channel         数据库连接通道: native(默认) | agent | auto。auto = 有 native
                      驱动走 native、没有则自动走 owljdbc agent（JVM sidecar）
    --jars-dir        owl-agent.jar 与驱动 jar 的检索目录（agent 通道；flag 优先于
                      yaml agent.jars_dir。owl-agent.jar 缺失时首次连接自动从
                      owljdbc release 下载，离线环境按报错指引手动放置）
```

## owl-migrate init

Generate a configuration file from command-line parameters. Eliminates the need to manually craft YAML.

```
Usage:
  owl-migrate init [flags]

Flags:
  -s, --source-type string    Source database type (oracle/postgres/mysql/goldendb/oceanbase/panweidb/opengaussdb)
      --source-dsn string     Source database DSN
      --source-schema string  Source database schema/database name
  -t, --target-type string    Target database type
      --target-dsn string     Target database DSN (optional for DDL-only workflows)
      --target-schema string  Target database schema (defaults to source-schema if empty)
  -m, --metadata-type string  Metadata source: csv or database (default "database")
  -o, --output string         Output configuration file path (default "./migrate.yaml")
      --slots string          Build from a JSON SlotRequest (deterministic assembly; "-" = stdin)
      --print                 Write the generated config to stdout instead of a file
```

Slot mode (AI-tool / scripting interface) — the JSON schema lives in `internal/configbuild/slots.go`:

```bash
cat slots.json | owl-migrate init --slots - --print > migrate.yaml
```

The builder assembles DSNs from parts (host/port/user/password/database), validates WHERE fragments, and applies filters/columns/column_types as first-class inputs — the same builders back the `/api/v1/ai/plan` endpoint, where the LLM only fills slots and never touches credentials or YAML structure.

Example:

```bash
owl-migrate init \
  --source-type oracle \
  --source-dsn "oracle://user:pass@host:1521/service" \
  --source-schema SCOTT \
  --target-type postgres \
  --target-dsn "postgres://user:pass@localhost:5432/migrate" \
  --target-schema public \
  -o ./migrate.yaml
```

## owl-migrate version

Show the build identity plus what this binary can actually reach: the
`database/sql` drivers linked in and the dialects compiled in. Both depend on
the build tag set, so this is the way to check a build flavor without
attempting a connection.

```
Usage:
  owl-migrate version
```

Output for a full build (`-tags "ob og gdb"`, the flavor the release binaries use):

```
owl-migrate 0.8.0 (commit: bba6930, built: 2026-12-03 10:26:58)
  commit:       bba6930
  built:        2026-12-03 10:26:58
  drivers:      postgres, mysql, oracle, opengauss, oboracle
  dialects:     dm, goldendb-mysql, goldendb-oracle, mysql, oceanbase-mysql, oceanbase-oracle, opengaussdb, opengaussdb-mysql, opengaussdb-oracle, oracle, panweidb, panweidb-mysql, panweidb-oracle, postgres
  not linked:   sqlite3 (-tags sqlite3), duckdb (-tags duckdb)
```

A base build (`make build`, no tags) reports the gap instead of failing at
connect time:

```
owl-migrate 0.8.0
  commit:       unknown
  built:        unknown
  drivers:      postgres, mysql, oracle
  dialects:     dm, mysql, oracle, postgres
  not linked:   opengauss (-tags og), oboracle (-tags ob), sqlite3 (-tags sqlite3), duckdb (-tags duckdb)
```

`drivers` lists only the drivers `Open` can actually select for this tool; the
driver aliases and dependency drivers that show up in `sql.Drivers()` (for
example `mogdb`, or the `sqlite` driver of a transitively imported library) are
omitted. A name under `not linked` means connecting to that dialect fails with
`database/sql driver "X" is not compiled into this binary; rebuild with -tags Y`
— rebuild using the matching Makefile flavor (`make build/og`, `make build/ob`,
`make build/gdb`, `make build/full`).

## owl-migrate validate

Validate metadata from CSV files or a live database. Checks referential integrity — FK references, trigger table references, and missing primary keys.

```
Usage:
  owl-migrate validate [flags] (config passed via -c flag)
```

Output:

```
Validation passed: 4 tables, 2 views loaded
```

Or with issues:

```
Validation found 2 issue(s):
  [ERROR] foreign key FK_DEPT references non-existent table SCOTT.DEPT
  [WARNING] table SCOTT.BONUS has no primary key
```

## owl-migrate export

Unified export command with three subcommands for DDL, data, and INSERT SQL generation.

```
Usage:
  owl-migrate export [command]

Available Commands:
  ddl         Generate DDL from metadata
  data        Export data from source database to CSV/SQL/XLSX files
  insert      Generate INSERT SQL from CSV data files (offline)
```

### owl-migrate export ddl

Generate DDL (CREATE TABLE / INDEX / VIEW / SEQUENCE / TRIGGER / FUNCTION / PACKAGE / etc.)
from metadata for the target dialect.

```
Usage:
  owl-migrate export ddl [flags] -c <config>

Flags:
  -o, --output string              Output directory for DDL files (default "./output/ddl/")
      --no-quote-identifiers       Output bare identifiers without quoting (compatibility)
```

The command generates **per-object** SQL files using the naming convention:

```
{schema}.{object_name}.{type}.sql
```

Generated object types (all three core dialects support Table/Index/View/Trigger/Function;
Oracle additionally supports Sequence/Synonym/MView/Package):


| Type | File pattern | Description | MySQL | Oracle | PG | SQLite3 |
|---|---|---|---|---|---|---|---|
| Table | `scott.emp.table.sql` | CREATE TABLE | ✅ | ✅ | ✅ | ✅ |
| Index | `scott.emp.idx_emp_ename.index.sql` | CREATE INDEX / UNIQUE INDEX / BITMAP | ✅ | ✅ | ✅ | ✅ |
| View | `scott.emp_view.view.sql` | CREATE VIEW | ✅ | ✅ | ✅ | ✅ |
| Sequence | `scott.seq_emp_id.sequence.sql` | CREATE SEQUENCE | — | ✅ | ✅ | — |
| Synonym | `scott.emp_syn.synonym.sql` | CREATE [PUBLIC] SYNONYM | — | ✅ | — | — |
| Materialized View | `scott.emp_mv.mview.sql` | CREATE MATERIALIZED VIEW | — | ✅ | ✅ | — |
| Trigger | `scott.trg_emp_sal.trigger.sql` | CREATE [OR REPLACE] TRIGGER | ✅ | ✅ | ✅ | ✅ |
| Function | `scott.get_emp_count.function.sql` | CREATE [OR REPLACE] FUNCTION | ✅ | ✅ | ✅ | — |
| Package | `scott.pkg_emp.package.sql` | CREATE OR REPLACE PACKAGE | — | ✅ | — | — |
| Package Body | `scott.pkg_emp.package_body.sql` | CREATE OR REPLACE PACKAGE BODY | — | ✅ | — | — |

DDL generation behavior is controlled by `ddl.*` config options — see [Configuration Reference](config.md).

The old `gen-ddl` command is preserved as a hidden alias for backward compatibility.

### owl-migrate export data

Export data from the source database to CSV (default), SQL, or XLSX files.

```
Usage:
  owl-migrate export data [flags] -c <config>

Flags:
  -o, --output string          Output directory for export files (default "./output/data/"; the
                               config's export.output_dir applies unless -o is given)
      --tables string          Comma-separated tables to export; overrides export.tables.include (supports schema.table)
      --where string           Filtered export: "PATTERN: where-fragment" entries, comma-separated; overrides export.filters
                               e.g. 'SCOTT.EMP: deptno=20'
      --format string          Output format: csv (default), sql, xlsx, tsv; overrides export.format
      --no-quote-identifiers   Output bare identifiers without quoting (compatibility)
  -d, --data string            Offline mode: directory with {schema}.{table}.csv files (no database needed)
      --xlsx string            Offline mode: XLSX file with @ data sheets (no database needed)
```

A data-export config only needs the `metadata`, `source` and `export` sections —
**no `ddl.target_dialect` and no `target`** (those are only required by commands
that generate target-dialect SQL). The quickest way to get one:

```bash
owl-migrate init --scenario export --source-type goldendb \
  --source-dsn "user:pass@tcp(host:3306)/app" --source-schema app -o ./export.yaml
owl-migrate export data -c ./export.yaml --tables DEPT,EMP
```

```yaml
metadata:
  type: database
source:
  type: goldendb          # or goldendb-oracle for the Oracle-compatible mode
  dsn: "user:pass@tcp(host:3306)/app"
  schema: app
export:
  output_dir: ./output/data/
  format: csv             # csv | sql | xlsx | tsv
  tables:
    include: ["*"]
```

Before reading any data the command extracts only the core objects (tables,
columns, primary keys) through the database's YAML metadata profile, so a
peripheral dictionary difference (missing view/package/system views) never
blocks a data export. Run with `--log-level debug` to see every executed
metadata SQL, its binds and row counts; `owl-migrate show-query <type>` and
`owl-migrate profile test` print and dry-run the same queries (see
[元数据查询方案](metadata-profiles.md)).

Key features:

- **Multi-format output**: CSV (default), SQL (INSERT statements), XLSX (Excel workbook), TSV (tab-separated).
- **Filtered export (WHERE)**: `export.filters` / `--where` narrows rows per table; a conditional-COUNT gate validates the predicate against the source (syntax/column/permission errors abort before any data moves) and records the source-side expected count. Deterministic predicates only (keyset pagination); no bind placeholders, `;` or comments in fragments. See docs/filtered-export.md.
- **Column projection & rename**: `export.columns.include` (list order = output order) + `rename`; migrate auto-created tables match the CSV column set exactly; primary keys must survive projection.
- **Fallback to LIMIT**: Tables without primary keys use LIMIT-only pagination (less efficient but works for any table).
- **Parallel export**: Multiple tables exported concurrently (controlled by `export.parallel.max_workers`).
- **Binary data handling**: BLOB/BYTEA/RAW columns are hex-encoded in CSV, TSV and SQL output.
- **Datetime formatting**: Timestamps are exported in compact `yyyyMMddHHmmss` format.
- **RFC 4180 CSV**: Values containing delimiters, quotes, or newlines are properly quoted.
- **Continue on error**: By default, one failing table doesn't abort the entire export (table-level error isolation).

Output files by format:

| Format | File pattern |
|---|---|
| CSV | `{schema}.{table}.csv` |
| SQL | `{schema}.{table}.insert.sql` |
| XLSX | `{schema}.{table}.xlsx` |
| TSV | `{schema}.{table}.tsv` |

The format is controlled by `export.format` in the config file (`csv`, `sql`, `xlsx`, or `tsv`).
Online export writes SQL in the **source** database's dialect; the offline modes
(`-d` / `--xlsx`) use `ddl.target_dialect` for SQL output and default to PostgreSQL
when it is unset.

The old `export` command is now `export data`.

### owl-migrate export insert

Generate INSERT SQL statements from CSV data files. **Offline mode** — no database connection required.

```
Usage:
  owl-migrate export insert [flags]

Flags:
  -o, --output string    Output directory for INSERT SQL files (default "./output/insert/")
  -d, --data string      Directory containing CSV data files (default "./output/data/")
      --dialect string   Target dialect: oracle/postgres/mysql (default "postgres")
  -n, --batch-size int   VALUES rows per INSERT statement (default 100)
      --truncate                  Add TRUNCATE TABLE before INSERT
      --no-quote-identifiers       Output bare identifiers without quoting (compatibility)
```

The command reads CSV data files named `{schema}.{table}.csv` and produces dialect-specific INSERT SQL:

- **PostgreSQL/Oracle**: Wraps INSERT batches in `BEGIN`/`COMMIT` transactions; commits every `--batch-size` rows.
- **MySQL**: Uses single INSERT statements without explicit transaction wrappers.
- **Dialect-specific escaping**: Oracle treats empty strings as NULL; MySQL uses backtick quoting.
- **NULL detection**: The null marker (default `\N`) is converted to SQL `NULL`.
- **Numeric detection**: Numeric values are not quoted in the generated SQL.

Example output:

```sql
BEGIN;

INSERT INTO "SCOTT"."EMP" ("EMPNO", "ENAME", "JOB")
VALUES
  (7369, 'SMITH', 'CLERK'),
  (7499, 'ALLEN', 'SALESMAN');

COMMIT;
```

The old `gen-insert` command is preserved as a hidden alias for backward compatibility.

## owl-migrate gen-select

Generate paginated SELECT statements for data export. Supports two pagination methods.

```
Usage:
  owl-migrate gen-select [flags] -c <config>

Flags:
  -o, --output string        Output directory for SELECT files (default "./output/select/")
      --batch-method string        Pagination method: cursor/offset (default "cursor")
  -n, --page-size int              Rows per batch (default 5000)
      --no-quote-identifiers       Output bare identifiers without quoting (compatibility)
```

Generated SQL files contain one SELECT statement per table with:

- **Cursor-based pagination** (default): Uses PK columns in ORDER BY with WHERE pk > last_value. Efficient for large tables.
- **Offset-based pagination**: Uses LIMIT/OFFSET. Simpler but less efficient for deep pages.

Example output (`./output/select/scott.emp.select.sql`):

```sql
SELECT "EMPNO", "ENAME", "JOB", "MGR", "HIREDATE", "SAL", "COMM", "DEPTNO"
FROM "SCOTT"."EMP"
ORDER BY "EMPNO"
LIMIT 5000;
```

## owl-migrate import

Import CSV data files into the target database.

```
Usage:
  owl-migrate import [flags] -c <config>
Flags:
      --tables string        Comma-separated tables to import (supports schema.table)
      --no-quote-identifiers       Output bare identifiers without quoting (compatibility)
```

Key features:

- **Automatic table creation**: Creates target tables if they don't exist (with type mapping).
- **Batched transactions**: Configurable `commit_interval` controls rows per transaction.
- **Parallel import**: Multiple tables imported concurrently (controlled by `import.parallel.max_workers`).
- **Data transforms**: DateTime format conversion, string trimming, NULL value normalization.
- **Encoding conversion**: Supports GBK, LATIN1, ISO-8859-*, Windows-1252 to UTF-8 conversion.
- **Error policies**: Per-row error handling — stop, skip, or log only.
- **Truncate before import**: Optional TRUNCATE TABLE before inserting data.
- **Boolean mapping**: Converts 'true'/'false'/'yes'/'no' strings to numeric (1/0) for MySQL/Oracle boolean columns.
- **Binary data**: Hex-encoded BLOB/BYTEA columns are decoded during import.
- **Oracle session setup**: Automatically sets NLS_DATE_FORMAT and NLS_TIMESTAMP_FORMAT for Oracle targets.

## owl-migrate export-metadata

Connect to the live source database configured in the config and export metadata (tables, columns, primary keys, indexes, foreign keys, views, materialized views, sequences, synonyms, triggers, functions, packages, package bodies) as canonical CSV files (default), a single XLSX workbook, or SQL statements.

```
Usage:
  owl-migrate export-metadata [flags] -c <config>

Flags:
  -o, --output string   Output directory for CSV files, or file path for XLSX/SQL (default "./output/metadata/")
      --format string   Output format: csv (default), xlsx, sql
      --scope string    Export scope: all | schema:NAME | table:GLOB[,GLOB] | schema:NAME:table:GLOB[,GLOB] (default "all")
      --objects string  Comma-separated object types to export (default: all types supported by the source dialect)
```

### Scope

| Form | Meaning |
|---|---|
| `all` | The configured schema (`source.schema`) — errors when no schema is configured |
| `schema:NAME` | All objects of the named schema (one schema per run) |
| `table:GLOB[,GLOB]` | Tables of the configured schema whose names match the given globs |
| `schema:NAME:table:GLOB[,GLOB]` | Tables of schema `NAME` matching the given globs |

Glob matching is **case-insensitive** and supports `*`, `?`, and `[...]`
patterns (e.g. `table:EMP,DEPT*` matches `EMP`, `DEPT`, `DEPT_X`, …).
Table-level scopes keep the selected tables together with their attached
objects (columns, primary keys, indexes, foreign keys, triggers); standalone
objects (views, mviews, sequences, synonyms, functions, packages, package
bodies) are exported only for whole-schema scopes. Invalid scope strings are
rejected up front; a scope that matches nothing in a non-empty model fails
with an error listing the available schemas and near-name suggestions
(ADR-004).

### Object types

`--objects` takes a comma-separated list of object-type stems
(case-insensitive, deduplicated). The 13 canonical stems, in fixed order,
are:

```
tables, columns, primary_keys, indexes, foreign_keys, views, mviews,
sequences, synonyms, triggers, functions, packages, package_bodies
```

When `--objects` is empty, the exporter writes every object type the source
dialect supports. Requesting a type the source dialect cannot provide errors
out and lists the unsupported types together with the supported stem list
(capability matrix, ADR-004).

### Output

- **CSV (default)** — one file per object-type stem (`tables.csv`,
  `columns.csv`, …, `package_bodies.csv`), written to `--output` (default
  `./output/metadata/`). Column layout per file is specified in
  [CSV Metadata Format](csv-format.md) — the single spec shared by the csv
  exporter writer and the csv metadata loader.
- **XLSX** — a single workbook; `--output` is then a file path (one sheet per
  exported type).
- **SQL** — INSERT statements targeting the system metadata tables. Only
  meaningful for Oracle-family sources; any other source dialect is rejected
  (`--format sql` errors per ADR-004).

The Web UI exposes the identical export through `POST
/api/v1/metadata/export` (page `/export-metadata`) with request fields
`source` / `format` / `scope` / `objects`; the CLI command and the serve
endpoint share one implementation (`service.ExportMetadataFiles`,
`service.ParseMetadataExportScope`).

Example:

```bash
owl-migrate export-metadata -c ./migrate.yaml --format csv \
  --scope schema:SCOTT:table:EMP,DEPT* --objects tables,columns,views \
  -o ./output/metadata/
```

## owl-migrate migrate

End-to-end migration: source database → target database in a single command.

```
Usage:
  owl-migrate migrate [flags] -c <config>

Flags:
      --temp-dir string        Temporary directory for CSV files (default "./output/temp/")
      --skip-ddl               Skip table creation in target (data-only migration)
      --continue-on-error      Continue processing remaining tables even if some fail
      --sql-out string         Output directory for INSERT SQL files (offline mode, skips target DB)
      --tables string             Comma-separated tables to migrate; overrides export.tables.include (supports schema.table)
      --where string              Filtered migration: "PATTERN: where-fragment" entries, comma-separated; overrides export.filters (report carries "filtered": true)
      --resume                    Resume from previous migration state (skips completed tables; refuses if export.filters changed)
  -r, --report string             Migration report output path (default "./output/migration_report.json")
      --no-quote-identifiers       Output bare identifiers without quoting (compatibility)
```

Example:

```bash
owl-migrate migrate -c ./migrate.yaml --tables DEPT,EMP
```

### Migration Steps

```
1. Load metadata (CSV or live source database)
2. Connect to source database
3. Connect to target database (skipped in --sql-out mode)
4. Create target tables (skipped with --skip-ddl or --sql-out)
5. Export data from source to CSV (temporary files)
6. (Optional) Generate INSERT SQL files (when --sql-out is set)
7. Import CSV data into target database (skipped in --sql-out mode)
8. Generate migration report
```

### SQL Output Mode

Use `--sql-out` to generate dialect-specific INSERT SQL files instead of writing directly to the target database. This is useful for:

- Reviewing and editing data before applying
- Offline migration (no network to target)
- Auditing what data will be inserted
- Applying data changes manually or through a separate process

### Checkpoint/Resume

The `migrate` command maintains a checkpoint file (`migrate_progress.json`) in `--temp-dir`. Each table's export and import status is recorded. When resuming:

- **SUCCESS** tables are skipped (no re-export or re-import)
- **FAIL** tables are truncated and re-imported from scratch
- The export is tracked separately from import, so tables that were exported but not yet imported in a previous run resume from the import phase

```bash
# Initial run (fails partway)
owl-migrate migrate -c ./migrate.yaml

# Resume — skips completed tables, retries failed ones
owl-migrate migrate -c ./migrate.yaml --resume
```

### Continue on Error

With `--continue-on-error`, per-table export or import failures are logged but the migration continues with remaining tables. The exit code is 0 even if some tables failed. Tables that fail are marked FAIL in the checkpoint for retry on the next `--resume` run.

### Migration Report

By default, a JSON report is written to `./output/migration_report.json`:

```json
{
  "source_dialect": "oracle",
  "target_dialect": "postgres",
  "status": "PARTIAL",
  "total_expected": 142,
  "total_actual": 140,
  "total_skipped": 2,
  "total_errors": 0,
  "tables": [
    { "schema": "SCOTT", "table": "EMP", "expected": 14, "actual": 14, "skipped": 0, "errors": 0 },
    { "schema": "SCOTT", "table": "DEPT", "expected": 4, "actual": 4, "skipped": 0, "errors": 0 }
  ]
}
```

## owl-migrate diff

Compare the data of two databases of the same family table by table and
reconcile the differences. `source` is the left ("基库") database, `target`
the right one. See [docs/data-diff.md](data-diff.md) for the full guide.

```
Usage:
  owl-migrate diff [flags]              compare + write reports
  owl-migrate diff show [flags]         browse diff.db (tables or rows)
  owl-migrate diff report [flags]       re-export reports from diff.db
  owl-migrate diff sync [flags]         apply recorded differences

Compare flags:
      --tables string        comma-separated tables to compare (S.T / S.* / *.T / glob)
      --keys string          compare-key overrides: "SCHEMA.TABLE: col1,col2" (';' separated)
      --where string         filtered comparison: "PATTERN: where-fragment", comma-separated
      --ignore string        comma-separated column patterns excluded from comparison
  -o, --output string        run directory for diff.db and the reports
      --db string            explicit diff.db path (created, or resumed with --resume)
      --resume               continue an interrupted run
      --report string        comma-separated report formats: json,html,csv,xlsx (default json,html)
      --workers int          tables compared concurrently (default 4)
      --batch-size int       keyset batch size (default 2000)
      --max-diffs int        stored differences per table, 0 = unlimited (default 100000)
      --snapshot string      none (default) | consistent (one repeatable-read transaction per side)
      --reverify             re-read every listed difference after the scan and drop transient ones
      --fail-on-diff         exit with code 3 when any difference is found (for CI)

diff show flags:  --db --table --type ONLY_LEFT,ONLY_RIGHT,MODIFIED --sync-status --q --limit --offset
diff report flags: --db -o --report
diff sync flags:
      --to string            right | left | merge (required)
      --tables string        comma-separated table keys to limit the sync to
      --types string         comma-separated ONLY_LEFT,ONLY_RIGHT,MODIFIED
      --rows string          individual differences: "S.T: id,id; S2.T2: id"
      --directions string    per-table direction override: "S.T: l2r; S2.T2: r2l"
      --selection string     JSON file naming what to apply (what owl-migrate serve writes)
      --conflict string      merge policy for modified rows: left (default) | right | newer
      --newer-col string     merge --conflict newer: the column whose later value wins
      --allow-delete         permit DELETE statements (off by default)
      --dry-run              only show what would be applied
      --sql-out string       write SQL scripts (plus rollback) instead of executing
      --batch int            statements per transaction (default 500)
      --on-error string      stop (default) | skip_row
      --no-recheck           skip the pre-image recheck before UPDATE/DELETE (not recommended)
      --no-backup            do not write rollback SQL
      --disable-constraints  relax foreign keys on the destination for the sync
      --disable-triggers     disable triggers on the destination for the sync
      --yes                  skip the confirmation prompt
```

Every value is read back from the source database at sync time, a destination
row that changed since the compare is reported as CONFLICT instead of being
overwritten, and the undo of everything applied is written to
`rollback_<side>_<timestamp>.sql` (reverse application order; a finished run
executes top to bottom).

## owl-migrate profile

Inspect, export, validate, and live-test YAML metadata query & canonical IR (`SchemaModel`) mapping profiles. Every SQL-catalog database (MySQL, Oracle, PostgreSQL, GoldenDB MySQL/Oracle, OceanBase, Dameng, and custom JDBC databases) executes directly from these profiles — see [元数据查询方案（YAML Profile）](metadata-profiles.md) for the file format.

```
Usage:
  owl-migrate profile list
  owl-migrate profile dump <dialect> [-o <file>]
  owl-migrate profile validate <file.yaml>
  owl-migrate profile test <dialect> [flags]
  owl-migrate profile ir-fields
```

`profile test` flags:

```
  -c, --config string   config whose source is used for the live test (default ./migrate.yaml)
      --dsn string      override source DSN
      --schema string   override source schema
      --file string     test a draft YAML profile file without saving it
      --object string   schemas|tables|columns|primary_keys|indexes|foreign_keys|views|mviews|
                        sequences|synonyms|triggers|functions|packages|package_bodies (default "tables")
      --limit int       max sample rows to fetch (default 10)
      --channel         native | agent | auto (global flag; agent-only databases such as dm need it)
```

Examples:

```bash
# List all built-in and user profiles (~/.owl/migrate/profiles/)
owl-migrate profile list

# Export GoldenDB MySQL profile for inspection or override
owl-migrate profile dump goldendb-mysql -o ~/.owl/migrate/profiles/goldendb-mysql.yaml

# Validate custom YAML syntax, inheritance chain, and IR mapping field names
owl-migrate profile validate ~/.owl/migrate/profiles/goldendb-mysql.yaml

# Live-test a single metadata query against the source configured in migrate.yaml:
# prints the effective SQL, raw sample rows and the mapped IR structs
owl-migrate profile test goldendb-mysql -c ./migrate.yaml --object tables --limit 5

# Dry-run an edited draft before saving it into ~/.owl/migrate/profiles/
owl-migrate profile test goldendb-mysql -c ./migrate.yaml --object views --file ./my-goldendb.yaml

# Show all canonical SchemaModel IR fields available for YAML mapping
owl-migrate profile ir-fields
```

## owl-migrate show-query

Print the exact metadata SQL (plus fallback queries and error policy) a dialect
will execute, read from its resolved YAML profile:

```
Usage:
  owl-migrate show-query <dialect> [object-type] [flags]

Flags:
      --yaml   output the full resolved metadata profile as YAML (with IR field mappings)
```

```bash
owl-migrate show-query goldendb-mysql            # every object type
owl-migrate show-query goldendb-mysql tables     # one object type, with its fallback SQL
owl-migrate show-query goldendb-oracle --yaml    # the whole resolved profile
```

## owl-migrate serve

Start the Web console (SPA + JSON API). No configuration file is needed: the
console creates and persists its own config.

```
Usage:
  owl-migrate serve [flags]

Flags:
      --host string              listen address (default "127.0.0.1"; binding a non-loopback
                                 address requires --token / OWL_MIGRATE_TOKEN)
      --port int                 listen port (default 8080)
      --open                     open the browser after startup
      --token string             bearer token (also OWL_MIGRATE_TOKEN)
      --config-out string        where configs saved from the UI are written (default ~/.owl/migrate/migrate.yaml)
      --config-dir string        reusable config library directory (default ~/.owl/migrate/configs/library/)
      --db string                SQLite job/event store (default ~/.owl/migrate/owl-migrate.db)
      --temp-dir string          per-job artifact directories (default ./output/temp/)
      --master-ipc-port int      master IPC port (0 = auto-select)
```

Pages: `#/drivers`（驱动与元数据方案：Java / owl-agent.jar 体检、JDBC jar 上传、YAML
方案编辑与在线试跑）、`#/datasources`、`#/config`、`#/metadata`、`#/export-metadata`、
`#/ddl`、`#/select`、`#/insert`、`#/migrate`、`#/export`、`#/import`、`#/jobs`、
`#/artifacts`、`#/ai`（AI 对话路由）. Jobs run in a worker
subprocess of the same binary with the saved config, and progress streams to the
page over WebSocket. The embedded documentation is served at `/docs/`. API
reference: [api-contract.md](api-contract.md).

