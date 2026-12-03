# 数据库元数据查询方案

本文档整理了 go-owl-migrate 项目中支持的数据库元数据查询方案，供后续开发数据库迁移/元数据工具时参考。

## 文档列表

| 文档 | 描述 |
|---|---|
| [Oracle](oracle.md) | Oracle `all_*` 字典视图的 9 大类元数据查询 |
| [PostgreSQL](postgresql.md) | PostgreSQL `information_schema` + `pg_catalog` 的 8 大类查询 |
| [MySQL](mysql.md) | MySQL `information_schema` 的 8 大类查询 |
| [DuckDB](duckdb.md) | DuckDB `information_schema` + `duckdb_indexes()` + `pg_catalog` |
| [SQLite3](sqlite3.md) | SQLite3 `sqlite_master` + PRAGMA 命令 |
| [复合方言](compound-dialects.md) | GoldenDB / OceanBase / PanWeiDB / OpenGaussDB 的映射关系 |
| [运行时数据迁移](runtime-data-migration.md) | 导出/导入阶段使用的 SQL 模式 |

## 查询架构（YAML 单一事实源引擎）

自 v0.8 起，所有 SQL 字典类数据库的元数据查询与通用 IR（`SchemaModel`）字段映射统一由声明式 YAML Profile 驱动（`internal/metadata/extractor/profiles/*.yaml` 内嵌 + `~/.owl/migrate/profiles/*.yaml` 全局覆写/新增 + `metadata.profile` 配置项覆写）：

```
用户指定 dbType + schema (或显式 metadata.profile)
        │
        ▼
 profile.Registry 解析（配置指定 > ~/.owl/migrate/profiles/ > 内置嵌入 YAML）
   ├── YAMLMetadataQuerier（MySQL / Oracle / PostgreSQL / GoldenDB MySQL & Oracle /
   │                        OceanBase MySQL & Oracle / Dameng / 自定义 JDBC 库）
   │     • 真实执行 SQL == show-query / profile dump 输出（单一事实源）
   │     • 支持 extends 继承、fallback_sql 自动降级、on_error (fail/warn_empty/skip)
   │     • NULL 安全按列名扫描 → 映射至 SchemaModel 通用 IR 结构体
   ├── DuckDBMetadataQuerier (*)  (PRAGMA / duckdb_indexes)
   └── SQLite3MetadataQuerier (*) (sqlite_master + PRAGMA)
        │
        ▼
 ExtractWithOptions() → SchemaModel
   ├── CoreDataObjects() (export data 仅提取 tables / columns / primary_keys)
   └── 全量提取（tables / columns / primary_keys / indexes / foreign_keys /
                 views / mviews / sequences / synonyms / triggers /
                 functions / packages / package_bodies）
```

> `(*)` DuckDB 和 SQLite3 需要构建标签支持（`//go:build duckdb` 和 `//go:build sqlite3`），不在默认/发布构建中。
> 使用 `owl-migrate profile list` / `profile dump <type>` / `profile test <type>` 或 Web 控制台 `#/drivers` 可直接观测、修改并在线试跑任意库的元数据查询方案。

## 支持功能矩阵

| 数据库 | 表 | 列 | 主键 | 索引 | 外键 | 视图 | 序列 | 触发器 | 同义词 |
|---|---|---|---|---|---|---|---|---|---|
| Oracle | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| PostgreSQL | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✗ |
| MySQL | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✗ | ✓ | ✗ |
| GoldenDB（MySQL 模式） | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✗ | ✓ | ✗ |
| GoldenDB（Oracle 模式） | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| OceanBase（MySQL 模式） | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✗ |
| OceanBase（Oracle 模式） | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| 达梦 / TimesTen（Agent 通道） | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| DuckDB | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✗ | ✗ |
| SQLite3 | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✗ | ✓ | ✗ |

「某类型是否定义了某类对象的查询」可用 `owl-migrate show-query <类型> <对象>` 逐项确认；现场方案可在 `~/.owl/migrate/profiles/` 覆写或增补。

## 源码位置

- 提取器接口与方案解析: `internal/metadata/extractor/extractor.go`
- YAML 方案格式 / 继承 / 校验: `internal/metadata/extractor/profile/`
- 内置 YAML 方案: `internal/metadata/extractor/profiles/*.yaml`
- 通用 YAML 查询引擎（NULL 安全扫描、fallback、IR 映射）: `internal/metadata/extractor/yaml_querier.go`
- 全局方案目录（`~/.owl/migrate/profiles/`）与 agent 设置: `internal/profile/store.go`
- Oracle 包装器（版本探测 / 占位符 / DDL 钩子）: `internal/metadata/extractor/oracle.go`
- PostgreSQL 包装器: `internal/metadata/extractor/postgres.go`
- MySQL 包装器: `internal/metadata/extractor/mysql.go`
- DuckDB 提取器: `internal/metadata/extractor/duckdb.go`
- SQLite3 提取器: `internal/metadata/extractor/sqlite3.go`
- 元数据模型: `internal/metadata/model.go`
- 运行时导出: `internal/transfer/exporter/exporter.go`
- 运行时导入: `internal/transfer/importer/importer.go`
