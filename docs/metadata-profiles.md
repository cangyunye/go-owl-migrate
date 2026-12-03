# 元数据查询方案（YAML Profile）

每个数据库「怎么查表、列、主键、索引、视图、同义词、序列……」以及「查询结果怎么
映射成通用结构（`SchemaModel` IR）」，全部写在声明式 YAML 里。内置方案随二进制嵌入，
可以直接查看、导出、只覆写其中一条查询，或者用它接入一个全新的数据库——不需要改
代码、不需要重新编译，也不再有任何「黑盒字典查询」。

本文是格式与用法的参考。各数据库实际的 SQL 语义见
[database-metadata/index.md](database-metadata/index.md)。

## 它解决什么问题

| 以前 | 现在 |
|------|------|
| 元数据 SQL 写死在 Go 代码里，`show-query` 展示的与实际执行的并不总是同一条 | **单一事实源**：`show-query`、`profile dump`、Web 试跑与真实执行读的是同一份 YAML |
| 某个视图/列不存在（如 GoldenDB 缺 `statistics.expression`）就整次失败 | `fallback_sql` 自动降级、`on_error` 按对象决定失败还是留空，`NULL` 值一律安全扫描 |
| 现场字典与标准库有差异，只能反馈等修复 | `~/.owl/migrate/profiles/<type>.yaml` 只覆写出错的那一条，其余继承内置 |
| 新数据库要写一个 Go 提取器才能接入 | 一份 YAML 同时声明 JDBC 连接（`jdbc:`）与元数据查询（`queries:`），保存即生效 |

## 内置方案

`owl-migrate profile list`：

```
NAME                   FAMILY    PLACEHOLDER  SOURCE   OBJECTS  DISPLAY
dameng                 oracle    :N           builtin  13       达梦 (DM8) / TimesTen
goldendb-mysql         mysql     ?            builtin  8        GoldenDB (MySQL 模式)
goldendb-oracle        oracle    :N           builtin  13       GoldenDB (Oracle 模式)
mysql                  mysql     ?            builtin  8        MySQL (标准)
oceanbase-mysql        mysql     ?            builtin  9        OceanBase (MySQL 模式)
oceanbase-oracle       oracle    :N           builtin  13       OceanBase (Oracle 模式)
oceanbase-oracle-wire  oracle    ?            builtin  13       OceanBase (Oracle MySQL线协议)
oracle                 oracle    :N           builtin  13       Oracle (标准 12c/19c/21c)
oracle-narrow          oracle    :N           builtin  13       Oracle 窄字典基线
postgres               postgres  $N           builtin  10       PostgreSQL / openGauss / PanWeiDB
```

`goldendb`（不带后缀）等价于 `goldendb-mysql`。`SOURCE` 列在放入用户方案后变成
`override`（覆写内置）或 `custom`（新增）。SQLite3 / DuckDB 走 `PRAGMA`，仍由内置
Go 提取器处理（需 `-tags sqlite3` / `-tags duckdb`），不在 YAML 方案体系内。

## 三分钟上手

```bash
# 1) 这个库到底执行了哪些 SQL？（对象类型可省略，列出全部）
owl-migrate show-query goldendb-mysql
owl-migrate show-query goldendb-mysql tables      # 含 fallback SQL 与 on_error 策略
owl-migrate show-query goldendb-oracle --yaml     # 整份合并后的方案（含 IR 字段映射）

# 2) 对着真实库试跑一条查询：看实际 SQL、原始行、映射后的通用结构
owl-migrate profile test goldendb-mysql -c ./migrate.yaml --object primary_keys --limit 2

# 3) 可以映射到哪些字段？
owl-migrate profile ir-fields
```

`profile test` 的输出是一段 JSON，可直接判断「SQL 对不对、列名有没有映射上」：

```json
{
  "object": "primary_keys",
  "profile": "goldendb-mysql",
  "profile_source": "builtin",
  "executed_sql": "SELECT\n  tc.table_name,\n  tc.constraint_name, …",
  "fallback_index": 0,
  "binds": ["default_db"],
  "elapsed_ms": 67,
  "columns": ["TABLE_NAME", "CONSTRAINT_NAME", "COLUMN_NAME", "ORDINAL_POSITION"],
  "raw_rows": [
    { "table_name": "DEPT", "constraint_name": "PRIMARY", "column_name": "DEPTNO", "ordinal_position": 1 }
  ],
  "mapped_ir": [
    { "TableSchema": "default_db", "TableName": "DEPT", "ConstraintName": "PRIMARY",
      "ColumnName": "DEPTNO", "OrdinalPosition": 1 }
  ],
  "status": "ok"
}
```

`fallback_index` 非 0 表示主 SQL 失败后由第 N 条 `fallback_sql` 接管；`status` 取值
`ok | fallback_ok | warn_empty | skipped | error`。方案没有定义该对象时返回
`skipped`。只想看执行细节而不改任何东西时，给任何命令加 `--log-level debug`，
每条元数据 SQL 都会连同绑定参数、命中方案、行数、耗时一起打印
（`extractor.query` / `extractor.query.done` / `extractor.query.degraded`）。

## 只覆写一条查询

把内置方案导出成文件、改需要改的那一条——其余全部自动继承：

```bash
mkdir -p ~/.owl/migrate/profiles
owl-migrate profile dump goldendb-mysql -o ~/.owl/migrate/profiles/goldendb-mysql.yaml
${EDITOR:-vi} ~/.owl/migrate/profiles/goldendb-mysql.yaml
owl-migrate profile validate ~/.owl/migrate/profiles/goldendb-mysql.yaml
owl-migrate show-query goldendb-mysql tables     # SOURCE 变为 override
```

文件名与内置方案同名时无需写 `extends`，它自动以内置版本为基线，并且**只覆盖你写
出来的字段**。所以文件也可以精简到只有一条查询：

```yaml
version: 1
name: goldendb-mysql
description: "现场定制：表清单排除临时表"
queries:
  tables:
    sql: |
      SELECT table_name, '' AS engine, '' AS table_comment, '' AS row_format,
             '' AS table_collation, 0 AS table_rows
      FROM information_schema.tables
      WHERE table_schema = ? AND table_type = 'BASE TABLE'
        AND table_name NOT LIKE 'jp\_%'
      ORDER BY table_name
    binds: ["schema"]
```

上面这份覆写里 `columns`、`primary_keys`、`indexes`……仍来自内置方案；`tables` 自己
没写的 `on_error`、`mapping` 也沿用内置值。删除该文件即恢复内置行为。

## YAML 结构参考

```yaml
version: 1                       # 方案格式版本（当前为 1）
name: mydb                       # 数据库类型名，用作 source.type / target.type，全局唯一
display_name: "MyDB"             # 展示名
description: "……"                # 说明
extends: mysql                   # 继承某个方案（可省略；与内置同名时自动继承内置版本）
family: mysql                    # mysql | oracle | postgres：决定连接语义族的默认占位符、
                                 # 分页/引用/DDL 基族
placeholder: "?"                 # "?" | ":N" | "$N"；缺省按 family 推导
schema_case: preserve            # preserve | upper | lower：绑定 schema 时的大小写处理

jdbc:                            # 可选：声明后该类型即可经 agent 通道（JDBC）连接
  driver_class: com.mydb.jdbc.Driver
  jar_globs: ["mydb-jdbc-*.jar"]
  url_template: "jdbc:mydb://{host}:{port}/{database}"
  dsn_syntax: url                # url | mysql-tcp | pg-kv | kv

queries:
  <对象名>:                      # 见下方「对象名」一节
    sql: |
      SELECT … WHERE owner = :1
    fallback_sql:                # 可选：主 SQL 报错时按顺序尝试，第一条成功的生效
      - |
        SELECT …
    binds: ["schema"]            # 与 SQL 中占位符按位置对应
    on_error: warn_empty         # fail（缺省）| warn_empty | skip
    enrich: oracle_partitions    # 可选：内置的后处理钩子名
    disabled: false              # true = 关闭从父方案继承来的这一类对象查询
    mapping:                     # 通用 IR 字段 ← 结果列
      table_name: table_name     # 简写：字段名: 列名
      nullable: { col: nullable, transform: oracle_nullable, default: "YES" }   # 完整写法
```

### 对象名

```
schemas, tables, columns, primary_keys, indexes, foreign_keys, views, mviews,
sequences, synonyms, triggers, functions, packages, package_bodies
```

`schemas` 用于连接测试后回填可用的 Schema 下拉；其余 13 类与
`owl-migrate export-metadata` 的对象类型一一对应。**数据导出（`export data`、
`migrate` 的导出阶段）只使用 `tables` / `columns` / `primary_keys` 三类**，因此
外围字典的差异不会阻断导出数据。

### `binds`

按顺序对应 SQL 里的占位符：

| 取值 | 含义 |
|------|------|
| `schema` | 当前 schema（先按 `schema_case` 处理） |
| `schema_upper` / `schema_lower` | 强制转大写 / 小写 |
| 其他字符串 | 按字面量绑定 |

SQL 里的占位符可以写成 `?`、`:1`、`$1` 任一种风格（单引号字符串字面量内的不会被
改写），加载时统一改写成方案的 `placeholder`。

### `on_error`

| 取值 | 主 SQL 与所有 `fallback_sql` 都失败时 |
|------|--------------------------------------|
| `fail`（缺省） | 整次元数据提取失败，错误信息带上方案名、对象名与出错的 SQL |
| `warn_empty` | 记一条 WARN 日志，该类对象按空结果继续 |
| `skip` | 不打印警告，该类对象按空结果继续 |

内置方案对外围对象（物化视图、包、同义词等）多采用 `warn_empty`，对表/列/主键
保持 `fail`。

### `mapping`：结果列 → 通用 IR 字段

左边的键是通用结构（`metadata.TableDef`、`metadata.ColumnDef` …）的字段名，
完整清单用 `owl-migrate profile ir-fields` 查看（含类型、是否必填与含义）。规则：

- `字段: 列名` 直接取该结果列；`字段: {col, default, transform}` 可再指定缺省值与
  归一化处理；
- 没写的字段，若结果里存在同名列也会自动取用；`table_schema` 等所属 Schema 字段
  缺省填当前 schema；
- 结果列名大小写不敏感；`NULL` 一律安全扫描，不会出现
  `converting NULL to string is unsupported`；
- 可用的 `transform`：`trim`、`upper`、`lower`、`yes_no`、`oracle_nullable`、
  `ob_yes_no`、`non_empty_yes`、`seq_int`；
- 校验时会拒绝不存在的 IR 字段名（`owl-migrate profile validate` 与 Web 保存都会报错）。

### `enrich`：内置后处理钩子

部分列的语义无法用一条 SQL 表达（例如 MySQL 的 `auto_increment` 藏在
`EXTRA` 列里、Oracle 的函数体要经 `DBMS_METADATA` 取回），内置方案通过钩子名引用
这些 Go 实现：

```
mysql_column_extra, mysql_partitions, oracle_partitions, oracle_functions_ddl,
oracle_mviews_ob_guard, oracle_packages_ddl, oracle_package_bodies_ddl,
pg_identity_sequences, pg_tables_enrich
```

自定义方案一般不需要写 `enrich`；继承内置方案时会自动沿用。

## 分层与继承

同名方案按 **配置内 > 用户目录 > 内置** 的顺序取用：

| 层 | 位置 | 用途 |
|----|------|------|
| 内置 | 二进制内嵌（源码 `internal/metadata/extractor/profiles/*.yaml`） | 基线 |
| 用户 | `~/.owl/migrate/profiles/<name>.yaml` | 长期覆写或新增；CLI、Web、任务 worker 子进程共用 |
| 配置内 | `migrate.yaml` 的 `metadata.profile: <文件路径>` | 临时试验某份草稿，只对这一份配置生效 |

继承（`extends`，或与内置同名）的合并规则：

- 顶层标量（`family`、`placeholder`、`schema_case`、`display_name` 等）非空即覆盖；
- `queries` 按**对象**合并：子方案某一类对象的 `sql` / `fallback_sql` / `binds` /
  `on_error` / `enrich` / `mapping` 中写了的覆盖，没写的沿用父方案；
- `disabled: true` 删除继承来的这一类对象；
- 继承链出现环会在加载时报 `cyclic metadata profile inheritance`。

`metadata.profile` 写的是**文件路径**而不是方案名；它不写入用户目录，适合先验证再
决定是否 `profile dump -o` 固化。全局目录位置随 `OWL_MIGRATE_HOME` 变化。

## 接入一个新数据库

一份文件同时解决「怎么连」和「怎么查」。以一个 MySQL 兼容库为例，
`~/.owl/migrate/profiles/mydb.yaml`：

```yaml
version: 1
name: mydb
display_name: "MyDB"
description: "MySQL 兼容；元数据查询在 mysql 方案基础上微调"
extends: mysql
family: mysql

jdbc:
  driver_class: com.mydb.jdbc.Driver
  jar_globs: ["mydb-jdbc-*.jar"]
  url_template: "jdbc:mysql://{host}:{port}/{database}?useSSL=false&characterEncoding=UTF-8"
  dsn_syntax: mysql-tcp

queries:
  views:
    on_error: warn_empty      # 该库不支持视图定义字典：留空继续，不让导出元数据失败
```

```bash
owl-migrate profile validate ~/.owl/migrate/profiles/mydb.yaml
owl-migrate profile list                      # 出现 mydb / custom
owl-migrate show-query mydb tables            # 继承自 mysql 的 SQL
```

随后把驱动 jar 放进 jar 检索目录（Web 端直接在「驱动与方案」页上传），在配置里
指定 `channel: agent`（或 `auto`）即可使用：

```yaml
source:
  type: mydb
  dsn: "user:pass@tcp(host:3306)/app"
  schema: app
  channel: agent
```

字段含义与 `owljdbc.profiles` 相同（见 [config.md](config.md) 的「外部 profile 注册」
一节）；`family` 仍决定连接语义族，目标端建表用的 DDL 方言由 `ddl.target_dialect`
决定（指向 `oracle` / `mysql` / `postgres` 中该库兼容的那个）。

## Web 端：驱动与方案（`#/drivers`）

`owl-migrate serve` 后打开 **驱动与方案**，在页面上完成同样的事：

- **环境体检**：Java 是否可用、`owl-agent.jar` 是否就位（缺失可一键拉取）、
  `jars_dir` 在哪里；每个数据库类型的 Native 驱动是否已编译、走 agent 时还缺哪个
  驱动 jar；
- **JDBC 驱动管理**：拖拽上传 `.jar`、查看每个 jar 被哪些方案匹配、删除；
- **方案列表**：标注 `内置 / 已覆写 / 自定义`，支持「克隆覆写」（如基于
  `goldendb-mysql`）与「新增数据库」；
- **YAML 编辑器**：右侧带通用 IR 字段速查表，保存前校验语法、继承链与 IR 字段名；
- **在线试跑**：选一个数据源与对象类型，立即看到实际执行的 SQL、是否命中
  `fallback_sql`、原始行与映射后的 IR；也支持对未保存的草稿试跑。

对应 API（契约见 [api-contract.md](api-contract.md)）：

| 方法与路径 | 用途 |
|---|---|
| `GET /api/v1/profiles` | 列出全部方案（来源、family、是否带 jdbc、支持的对象） |
| `GET /api/v1/profiles/ir-schema` | 通用 IR 字段字典（编辑器速查表） |
| `GET·PUT·DELETE /api/v1/profiles/{name}` | 读取 / 保存（校验后落盘并热注册）/ 删除或恢复内置 |
| `POST /api/v1/profiles/{name}/dry-run` | 在线试跑：`{datasource 或 type+dsn+schema+channel, object_type, draft_yaml?, limit}` |
| `GET·PUT /api/v1/agent/settings` | 全局 agent 设置（`jars_dir` / `agent_jar` / `java_home`） |
| `GET·POST /api/v1/agent/jars`、`DELETE /api/v1/agent/jars/{file}` | 列出 / 上传 / 删除驱动 jar |
| `POST /api/v1/agent/ensure-jar` | 确保 `owl-agent.jar` 就位 |
| `GET /api/v1/capabilities` | 当前部署的通道能力事实（Java、agent jar、各类型 native/agent 可用性） |
| `GET /api/v1/show-query?dialect=&object_type=` | 与 CLI `show-query` 同源 |

## 排错速查

| 现象 | 处理 |
|------|------|
| `no tables found in schema "X" (profile=Y)` | 该 schema 下确实没有表，或 schema 名不对。用 `profile test Y --object tables` 看 SQL 与绑定值；Oracle 族查询内部按 `UPPER(:1)` 匹配属主，大小写均可 |
| `converting NULL to string` | 不会出现在 YAML 方案里（全部 NULL 安全扫描）；若出现在自定义 `enrich`/Go 提取器路径请反馈 |
| 报错里带 `(SQL: …)` 与 `[profile/object]` | 这是 `on_error: fail` 的对象。先 `show-query <type> <object>` 看 SQL，再到该库手工执行定位缺的列/视图，然后覆写该条或加 `fallback_sql` |
| 日志出现 `extractor.query.degraded` | 某对象查询失败并按 `warn_empty` 留空；属于预期降级时无需处理，需要该对象时再修 SQL |
| 想确认到底走了哪份方案 | `profile list` 的 `SOURCE` 列；`profile test` 输出的 `profile_source` |
| `unsupported database type mydb` | 带自定义类型的那份配置加载时方案目录里没有 `mydb`；`profile list` 确认文件名是否为 `<name>.yaml` 且位于 `~/.owl/migrate/profiles/` |
| `no jar matching …` | 驱动 jar 不在检索目录或文件名不匹配 `jar_globs`；见 [config.md](config.md) 的 jar 检索顺序 |
