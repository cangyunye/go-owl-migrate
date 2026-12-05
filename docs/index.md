# go-owl-migrate Documentation

Offline-first database migration tool for Oracle, PostgreSQL, MySQL, and derivative databases (GoldenDB, OceanBase, PanWeiDB, OpenGaussDB).

## Documents

| Document | Description |
|---|---|
| [Getting Started](getting-started.md) | Installation, quick start, first migration |
| [CLI Commands](cli-commands.md) | Full command reference (init, export ddl/data/insert, export-metadata, gen-select, import, migrate, profile, show-query, serve) |
| [Configuration](config.md) | All configuration options with examples |
| [元数据查询方案（YAML Profile）](metadata-profiles.md) | 每个数据库的元数据 SQL 与通用 IR 字段映射都在可观测、可覆写的 YAML 里：查看 / 试跑 / 只覆写一条查询 / 用一份 YAML 接入新数据库 |
| [Filtered Export & Column Mapping](filtered-export.md) | WHERE 条件导出（条件 COUNT 门禁）、列投影/改名、按列类型转换 |
| [Scenario × CLI × Web 矩阵](scenario-cli-web-matrix.md) | `init --scenario` 各场景在 CLI 与 Web 端的能力对照审计 |
| [Agent 通道测试指南](agent-channel-testing-guide.md) | JDBC agent 通道（JVM sidecar）的用户测试方案：native 优先、agent 保底 |
| [CSV Metadata Format](csv-format.md) | CSV file format for offline schema definition |
| [Migration Pipeline](migration-pipeline.md) | End-to-end export/import pipeline, checkpoint/resume, error handling, encoding |
| [数据差异比对与双向同步](data-diff.md) | 同族两库逐行比对（键集分批、断点续传）与双向差异同步：默认禁删、写前复核、回滚 SQL |

| [Dialect & Type Mapping](dialect-mapping.md) | Supported dialects, type mapping system, database-specific behavior |
| [Developer Guide](development.md) | Project structure, testing, extending dialects |
| [Database Metadata Queries](database-metadata/index.md) | Full metadata query SQL reference per database type (Oracle, PostgreSQL, MySQL, DuckDB, SQLite3) |
| [Online Incremental Migration](online-migration.md) | Design for `owl-migrate online` (trigger CDC, replay, file-batch fallback) — status: draft |
| [Web API Contract](api-contract.md) | Frozen `/api/v1` HTTP API for the `owl-migrate serve` web mode, including security behavior |
| [Data Sources](data-sources.md) | Reusable connection profiles for the web UI (数据源): at-rest encrypted DSNs, config-form picker, dev/API notes |
| [QA: 陌生数据库数据导出](qa/unknown-database-export.md) | 陌生数据库导出数据的输入清单（连接串/元数据/映射）、DELETE/INSERT/CSV 导出能力与操作流程 |

## Quick Start

See the [README](../README.md#quick-start) for the quick-start commands, or
walk through the guided interview in [Getting Started](getting-started.md). The minimal
one-liner:

```bash
owl-migrate init --source-type oracle --source-dsn "oracle://user:pass@host:1521/service" \
  --source-schema SCOTT --target-type postgres \
  --target-dsn "postgres://user:pass@localhost:5432/migrate" --target-schema public
owl-migrate migrate -c ./migrate.yaml
```

## Supported Databases

| Database | Source Metadata Extraction | Target DDL Generation | Data Export | Data Import | Compound Dialect |
|---|---|---|---|---|---|
| Oracle | ✓ | ✓ | ✓ | ✓ | — |
| PostgreSQL | ✓ | ✓ | ✓ | ✓ | — |
| MySQL | ✓ | ✓ | ✓ | ✓ | — |
| GoldenDB (MySQL) | ✓ | ✓ | ✓ | ✓ | ✓ (embeds MySQL) |
| GoldenDB (Oracle) | ✓ | ✓ | ✓ | ✓ | ✓ (embeds Oracle) |
| OceanBase (MySQL) | ✓ | ✓ | ✓ | ✓ | ✓ (embeds MySQL) |
| OceanBase (Oracle) | ✓ | ✓ | ✓ | ✓ | ✓ (embeds Oracle) |
| PanWeiDB | ✓ | ✓ | ✓ | ✓ | ✓ (openGauss driver, PG wire) |
| OpenGaussDB | ✓ | ✓ | ✓ | ✓ | ✓ (openGauss driver, PG wire) |
| OpenGaussDB (Oracle A) | ✓ | ✓ | ✓ | ✓ | ✓ (openGauss driver, Oracle dialect, PG wire) |
| OpenGaussDB (MySQL B) | ✓ | ✓ | ✓ | ✓ | ✓ (openGauss driver, MySQL dialect, PG wire) |
| SQLite3 | ✓ | ✓ | ✓ | ✓ | — (embedded) |
| DuckDB | ✓ | ✓ | ✓ | ✓ | — (embedded) |
