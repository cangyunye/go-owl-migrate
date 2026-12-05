# 数据差异比对与双向同步（diff）

> 版本：v0.9.0 起。范围：同族数据库两两比对（MySQL↔MySQL、PostgreSQL↔PostgreSQL、Oracle↔Oracle、SQLite3↔SQLite3、DuckDB↔DuckDB，含各兼容方言），并可将差异同步到任意一侧。**比对只读**，不修改任何数据库。

## 概念模型

- **左库（基库）**：比对的主线。行按**比对键**排序后键集分页（`WHERE key > :cur ORDER BY key LIMIT n`），每批收口一个键区间 `(prev, last]`；右库在同一闭区间内读取全部行（无 LIMIT）。
- **按键配对，不按位置配对**：两侧在区间内按键值哈希连接。任一侧在区间内多行/少行都不会让后续批错位——这是 `OFFSET/LIMIT` 双侧分页做不到的。
- **首尾开放**：区间序列为 `(-∞, B₁], (B₁, B₂], …, (Bₘ, +∞)`，左库没有的尾部行（仅右库有）不会被漏掉。
- **比对键选择**（每表）：用户指定（`diff.keys`）→ 主键 → 第一个全列 NOT NULL 的唯一索引；都没有则该表只做结构差异与行数比对（`NO_KEY`），无法逐行同步。
- **值归一化**：数值去尾零（`10.00 == 10`，不经 float64）、时间按墙钟/瞬时点统一、CHAR 尾空格、JSON 语义比较、大对象以 xxh3 摘要判等（报告只存 256B 预览）。全部严格模式为默认，可在 `diff.normalize` 放宽。

### 差异类型

| 类型 | 含义 | 同步到右库（以左为准） | 同步到左库（以右为准） |
|---|---|---|---|
| `ONLY_LEFT` | 仅左库有 | 右库 INSERT | 左库 DELETE（需 `allow_delete`） |
| `ONLY_RIGHT` | 仅右库有 | 右库 DELETE（需 `allow_delete`） | 左库 INSERT |
| `MODIFIED` | 两侧都有但值不同 | 右库 UPDATE 为左库值 | 左库 UPDATE 为右库值 |

### 表级状态

`EQUAL`（一致）/ `DIFFERENT`（有数据差异）/ `SCHEMA_DIFF`（仅结构不同）/ `ONLY_LEFT` / `ONLY_RIGHT`（表仅单侧有）/ `NO_KEY` / `KEY_MISMATCH`（无可用比对键）/ `FAILED` / `INTERRUPTED`（可断点续传）。

## CLI

```bash
# 比对（配置写 source=左库, target=右库）
owl-migrate diff -c diff.yaml                       # 产出 diff.db + 报告
owl-migrate diff -c diff.yaml --resume              # 继续中断的比对
owl-migrate diff -c diff.yaml -o ./output/diff/run1 # 指定运行目录

# 浏览
owl-migrate diff show --db <diff.db> [--table S.T] [--type ONLY_LEFT] [--q 关键字]
owl-migrate diff report --db <diff.db> --report json,html,csv,xlsx

# 同步
owl-migrate diff sync --db <diff.db> --to right     # 右库 ← 左库
owl-migrate diff sync --db <diff.db> --to left      # 左库 ← 右库
owl-migrate diff sync --db <diff.db> --to merge     # 双向合并（永不删除）
```

### 常用 flags

| 命令 | flag | 说明 |
|---|---|---|
| `diff` | `--tables` | 逗号分隔表范围（`S.T` / `S.*` / `*.T` / glob），覆盖 `diff.tables.include` |
| | `--keys "S.T: id,seq"` | 指定比对键 |
| | `--where "S.T: deptno=20"` | 两库同加 WHERE 过滤 |
| | `--ignore` | 不参与比对的列（glob） |
| | `--batch-size` / `--workers` | 键集批大小（默认 2000）/ 并发表数（默认 4） |
| | `--max-diffs` | 每表最多记录的差异条数（默认 100000，0 = 不限；超出部分只计数并标 `truncated`） |
| | `--snapshot consistent` | 每侧一个可重复读事务（活库一致读） |
| | `--reverify` | 扫描后复核差异，剔除活库瞬时漂移 |
| | `--fail-on-diff` | 有差异时退出码 3（CI 用） |
| `diff sync` | `--to` | `right` / `left` / `merge`（必填） |
| | `--allow-delete` | 允许 DELETE（默认拒绝，拒绝的删除计入 SkippedDeletes） |
| | `--tables` / `--types` / `--rows` / `--directions` | 圈定同步范围（表/差异类型/单行/逐表方向） |
| | `--dry-run` | 只显示将执行什么 |
| | `--sql-out <dir>` | 不写库，只生成 SQL 脚本（DBA 审阅后人工执行） |
| | `--conflict left\|right\|newer` + `--newer-col` | merge 模式对值不同行的策略 |
| | `--on-error stop\|skip_row` | 出错策略（默认 stop，整批回滚） |
| | `--no-recheck` / `--no-backup` | 跳过写前复核 / 不写回滚（不推荐） |
| | `--disable-constraints` / `--disable-triggers` | 同步期间放宽目标库 |
| | `--yes` | 跳过终端确认（无终端的 worker 自动要求） |

### 产物

- `<运行目录>/diff.db` — SQLite 差异库（含逐行差异、同步状态、断点游标）
- `diff_report.json` / `.html` / `.xlsx`、`diff_summary.csv` / `diff_rows.csv`
- 同步执行时：`rollback_<side>_<时间戳>.sql`（按应用逆序，自上而下执行即可完整回滚）；`--sql-out` 时为 `sync_<方向>_<时间戳>.sql` 及其回滚脚本。

## 同步安全防线

1. **默认禁删**：不勾选/不传 `--allow-delete` 时 DELETE 一律跳过并计数，绝不静默删数据。
2. **写前复核（pre-image recheck）**：UPDATE/DELETE 前按主键重读目标行，与比对时不一致 → 标 `CONFLICT` 跳过并留原因；行已消失 → NOOP。INSERT 前也回读源库现值，不从报告预览取值（零精度损耗）。
3. **回滚 SQL 自动留存**：目标行旧镜像先写 `rollback_<side>_*.sql` 再执行；运行中断时脚本保持应用顺序并在文件头标注 UNFINISHED，正常结束才逆序重写。
4. **外键拓扑排序**：删除子→父、插入父→子（按目标库外键字典；字典不可用时按表名序并告知）。
5. **批事务 + SAVEPOINT**：每批一个事务、每语句一个保存点，`skip_row` 可单行挽救。
6. **逐行确认**：Web 端先预览精确 I/U/D 计数与目标库身份，含删除时确认按钮变红。

## 配置（`diff:` 段）

```yaml
metadata: {type: database}
source: {type: mysql, dsn: "root:***@tcp(10.0.0.1:3306)/app", schema: app}   # 左库（基库）
target: {type: mysql, dsn: "root:***@tcp(10.0.0.2:3306)/app", schema: app}   # 右库

diff:
  tables: {include: ["app.*"]}          # 左库表范围 glob；右库按表名配对（schema 名可以不同）
  keys: {"app.orders": [order_id, seq]} # 覆盖比对键
  schema_mapping: {app: app_bak}        # 左 schema → 右 schema
  ignore_columns: ["updated_at"]        # 不参与比对的列（插入仍随行携带）
  filters: {"app.orders": "created_at >= '2026-01-01'"}
  batch_size: 2000
  max_workers: 4
  max_diff_rows_per_table: 100000       # 0 = 不限
  output_dir: "./output/diff/"
  report_formats: [json, html]
  snapshot: none                        # none | consistent
  reverify: false
  normalize:
    time_precision: ""                  # second | millisecond | microsecond | nanosecond
    trim_char_spaces: false
    json_semantic: false
    float_epsilon: 0
  sync:
    allow_delete: false
    no_recheck: false
    no_backup: false
    batch_size: 500
    on_error: stop                      # stop | skip_row
    disable_constraints: false
    disable_triggers: false
```

两侧必须同族（`dbconn.Family`）：mysql 系 / postgres 系 / oracle 系（含 dm、timesten 等 agent 通道类型）/ sqlite3 / duckdb。跨族比对在启动时拒绝。

## Web 端（serve）

入口：侧边栏 **执行 → 差异比对**（`#/diff`）。

1. 选两侧数据库：当前配置的源/目标库、已保存数据源（`datasource:<名>`，服务端解密）或手填 DSN + Schema；页面强制两侧同族并默认把右侧对齐左侧的族。
2. 高级选项：表范围、忽略列、批大小、并发表数、每表差异上限、一致性快照、复核、时间精度、报告格式。
3. 启动后实时进度（WebSocket）；完成后进入报告页：KPI 汇总、表清单（状态筛选、勾选）、单表明细三 Tab（数据差异 / 结构差异 / 比对列），MODIFIED 行按差异列逐列左右对照高亮。
4. 同步：勾选差异行（逐行 →右库/→左库）或整表/全部；先出预览（精确计数、目标库脱敏身份、拒绝删除提示），确认后由 master 拉起 `diff sync` worker 执行；行状态实时回写（已同步/已跳过/冲突/失败）。`pending_only`（整表同步默认）只处理上次同步遗留的行。
5. 产物下载：报告五格式；同步任务的回滚/SQL 脚本在该任务详情页。

API 契约见 `docs/api-contract.md`（`/api/v1/diff*`）。

## 已知边界（如实告知）

- **文本键按字节精确匹配**：不区分大小写的排序规则（如 MySQL `..._ci`）下 `'abc'` 与 `'ABC'` 会被当作两个不同键。
- **MySQL 时间列以文本往返**：驱动不开 parseTime，`normalize.time_precision` 对 MySQL 时间列不生效。
- **结构差异不自动修复**：diff 只报告结构差异，不改表结构。
- **截断表的整表同步**：`max_diff_rows_per_table` 截断的表，CLI 选择性同步只覆盖已记录的差异；建议同步后重新比对（Web 整表同步带提示）。
- **大对象**：超过预览上限的值只存摘要，同步时从源库回读原值，不受影响。
