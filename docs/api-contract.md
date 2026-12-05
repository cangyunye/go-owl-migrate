# owl-migrate Web API Contract (v1)

Status: frozen for the 1.x line. Additive changes only (new optional fields,
new endpoints). Breaking changes ship as `/api/v2` in 2.0.

## Conventions

- Base path: `/api/v1`
- JSON requests/responses unless noted. Errors: `{"error": "<message>"}`
  with an appropriate 4xx/5xx status.
- Request bodies are limited: 2 MiB for config uploads, 1 MiB elsewhere.
  Oversized bodies receive 400 with a `request body too large` message.
  The two config-upload endpoints that allow 2 MiB are
  `POST /api/v1/config/upload` and `POST /api/v1/configs`; every other
  endpoint that reads a body is capped at 1 MiB.
- Same-origin only: no CORS headers are emitted; the Web UI is served from
  the same host.
- Authentication is delivered with Phase 1 (token middleware + SPA token
  prompt). Record it here when that phase lands; the contract reserves
  `Authorization: Bearer <token>` and `?token=` for WebSocket upgrades for
  that purpose. As of this phase there is **no authentication** — the server
  is intended for local/test-network use and is unauthenticated.

## Security notes

- `GET /api/v1/config` masks DSN passwords (`config.MaskDSN`), for both the
  `source` and `target` DSN values. The active-config download
  (`GET /api/v1/config/download`) and the saved-config library operations
  (`GET /api/v1/configs/{name}` download, `POST /api/v1/configs/{name}/load`)
  are all unmasked. The saved configs are returned byte-for-byte verbatim
  because they are file-equivalent operations and masking would break save
  round-trips; the active-config download instead re-serializes the in-memory
  config. The legacy `POST /api/v1/config/upload` echoes the submitted `yaml`
  verbatim in its response as well.
- Every generation run (DDL/SELECT/INSERT/metadata/export/offline export) is
  recorded in the job database; the `*/download` endpoints resolve the newest
  recorded output for their kind and survive server restarts. Ten outputs per
  kind are retained (`genOutputKeep`); older output directories are pruned
  from disk.
- Data sources are a **web-only** feature (reusable connection profiles). A
  stored DSN is **encrypted at rest** with AES-256-GCM. The key comes from the
  `OWL_MIGRATE_DS_KEY` environment variable, else a generated
  `~/.owl/migrate/.ds_key` file (`0600`). The key never leaves the server and
  is never returned by any endpoint. `GET /api/v1/datasources` and
  `POST /api/v1/datasources/{name}/pick` never include the DSN — nor its
  ciphertext. The config form stores a `datasource:<name>` reference in the
  DSN field instead; `POST /api/v1/scenarios/{name}/build` resolves that
  reference server-side and **masks** the resolved DSN in the returned
  preview (`config` map and `yaml`), while the persisted config keeps the
  real DSN so it stays offline-usable.

## Endpoints

| Method & path | Purpose |
|---|---|
| GET /api/v1/health | Liveness. Returns `{"status":"ok"}`. No auth. |
| GET /api/v1/jobs | Lists the most recent 100 jobs. |
| GET /api/v1/jobs/{id} | Returns one job descriptor. 404 if unknown. |
| GET /api/v1/jobs/{id}/events | Returns job progress events; optional `?after_seq=N` filters to newer events. |
| GET /api/v1/jobs/{id}/checkpoints | Returns the job's savepoint/checkpoint list. |
| GET /api/v1/jobs/{id}/output | Reports a sql-out job's INSERT SQL output directory, file list, and sizes. |
| GET /api/v1/jobs/{id}/output/download | Streams a completed job's SQL output as `tar.gz` (default), `zip`, or `raw` (`?format=`). 409 unless the job is `completed`. |
| GET /api/v1/dialects | Returns the sorted list of valid dialect names. **静态全量表**——不反映当前二进制/部署的实际可用性；按部署事实做 UI 置灰请用 `/api/v1/capabilities`。 |
| GET /api/v1/ai/status | AI 路由层的配置事实：`{enabled, provider, model, base_url, effort, key_set, key_env}`。零配置即 deepseek 预设（`deepseek-flash`）；`enabled`/`key_set` 仅反映密钥环境变量（`ai.api_key_env` 指向的变量，缺省 `OWL_AI_API_KEY`，回退 `DEEPSEEK_API_KEY`）是否存在，**永不应答密钥内容**。不发起供应商调用。 |
| POST /api/v1/ai/plan | 自然语言 → 配置草案（**不执行**）。入参 `{"utterance", "context"?, "session_id"?, "credentials"?: {"__PWD_mysql__": "…"}}`；内部流程 = 路由（LLM）→ 生成 migrate.yaml（LLM，凭据占位符协议）→ 服务端注入凭据 → `config.Load` 结构校验 → 校验错误回喂修复（≤ `ai.max_repair_rounds`）。返回 `{session_id, session, continuity, route, plan_id, yaml(脱敏), repair_rounds, warnings}`。会话接续：同意图沿用槽位；意图变化自动开新一轮（克隆槽位、不回放旧对话）并在 `continuity` 里说明；澄清/范围外不生成配置。**真实密码只在服务端内存与会话产物中出现，响应与日志均为脱敏形态**。会话存 `~/.owl/migrate/ai/sessions/`（SQLite，TTL 24h）。
| POST /api/v1/ai/plan/confirm | 确认并执行计划。入参 `{"session_id", "plan_id", "execute": bool, "credentials"?: {"__PWD_mysql__": "…"}}`：重新校验计划配置 → 激活为当前配置（保留部署级 `ai:` 段）→ `execute=true` 时按意图启动任务（migrate/export-data/import；生成器类意图仅激活）。**凭据在 confirm 时再次提供并即时注入**（计划草案只存哨兵占位符，会话/日志永不接触明文）；激活即终结确认流程（重复确认 409）。响应 `{ok, activated, job_id?, job_type?, next}`。 |
| POST /api/v1/ai/route | 自然语言 → 工具意图路由。入参 `{"utterance": "...", "context": ["前几轮原文，可选"]}`；服务端用内嵌路由提示词（与 `evals/ai-router` 同源）调供应商 LLM，返回 `{ok, route, result:{route, sub, confidence, missing_slots, out_of_scope, needs_clarify, reason}, usage, model}`。未配 key → 503；供应商失败/回复非 JSON → 502。**只路由不执行**；配置生成端点见设计稿 `docs/plans/2026-09-28-ai-chat-router-design.md`。 |
| GET /api/v1/capabilities | 当前部署的能力事实：`java`（JRE 是否可用）、`agent_jar`（owl-agent.jar 是否可解析，缺失时的下载 URL 与指引）、`types`（每个数据库类型 `{type, native, native_tag, agent, jar_path}`——native 驱动是否已编译、agent catalog 是否覆盖、驱动 jar 是否在 jars_dir 里）。owljdbc.profiles 注册的外部类型包含在 `agent` 列表中。纯探测，无下载、无连接。 |
| GET /api/v1/config | Returns the active config as JSON map; DSN passwords of `source`/`target` are masked. |
| PUT /api/v1/config | Replaces the active config from a JSON object and persists it. |
| GET /api/v1/config/download | Downloads the active config as `migrate.yaml` (re-serialized YAML, unmasked). |
| GET /api/v1/config/status | Reports the config path, on-disk status, dialect/type, metadata-loaded state, and the password-free `source`/`target` endpoint identities. Each identity carries `type`, `schema`, and — parsed from the real DSN server-side, since the browser only holds masked values — `user`, `host`, `port`, `database`, `label` ("user@host:port/database", or the file path for embedded databases) plus `ref` when the DSN is a `datasource:<name>` reference. Passwords never appear. `metadata_stale` is true when the loaded tables came from a different source than the config now specifies (schema/DSN/type/metadata path changed): the migrate page then re-extracts automatically, and generation endpoints refuse the stale model. A password-only change, a differently-written but equivalent DSN, a data-source reference to the same endpoint, or a config section that is simply omitted do **not** count as stale. |
| POST /api/v1/config/upload | Legacy config upload: parses submitted YAML, makes it active, persists verbatim, echoes scenario + form values. |
| GET /api/v1/configs | Lists the saved config library (name, size, modified, scenario, source/target types). |
| POST /api/v1/configs | Saves an uploaded config to the library, makes it active, returns name/scenario/values/yaml. |
| GET /api/v1/configs/{name} | Downloads a saved config's raw YAML (unmasked, file-equivalent). |
| POST /api/v1/configs/{name}/load | Makes a saved config active and returns its scenario + form values (YAML verbatim). |
| DELETE /api/v1/configs/{name} | Removes a saved config from the library. |
| POST /api/v1/metadata/load | Extracts metadata from the given `metadata`/`source` config and makes it active; returns table summaries. An empty body loads from the active config (the client only has masked DSNs). |
| GET /api/v1/metadata/tables | Returns all loaded tables with their columns, PKs, and row counts. |
| POST /api/v1/metadata/row-count | Exact `COUNT(*)` for the requested source tables. Body `{"tables":[{"schema":"public","name":"emp"}]}`; streams `application/x-ndjson`, one `{"schema","name","rows"}` per table **in request order** (a table that fails, or that is not in the loaded metadata, reports `{"error":"…"}` on its own line and does not stop the run), then a `{"done":true,"counted":N,"failed":M}` summary. Counts go to the caller only; the loaded metadata keeps its planner estimate. Needs loaded metadata plus a configured source; ≤1000 tables per request, 2 minutes per table (`source.query_timeout` overrides). The migrate view's table picker drives it: click a table to count it, or 「全量统计」 to walk the visible list top-to-bottom. |
| GET /api/v1/jobs/{id}/ws | WebSocket: streams job progress events, then a terminal message (`complete`/`cancelled`/`error`). A terminal `error` also carries `error: "<reason>"` (the worker's own fatal error, or its last stderr line). |
| POST /api/v1/migrate | Starts a migration job (relayed to the master IPC server). |
| POST /api/v1/migrate/preflight | Dry-run checks (config, metadata extractable, table selection, conditional-COUNT gate per export.filters entry, target ping; `?mode=sql-out` skips the target and the gate). Never writes or spawns a worker. |
| POST /api/v1/export | Starts a data-export job (relayed to the master IPC server). |
| POST /api/v1/import | Starts a data-import job (relayed to the master IPC server). |
| DELETE /api/v1/jobs/{id} | Cancels a running job (relayed to the master IPC server). |
| POST /api/v1/diff | Starts a compare job (`owl-migrate diff` worker). Body: `{left: {type, dsn, schema?}, right: {...}, options?: {…}}`; a side left out is the active config's, a `datasource:<name>` DSN is resolved server-side. Options mirror the `diff:` config section (tables, keys, ignore_columns, filters, batch_size, max_workers, max_diff_rows_per_table, report_formats, snapshot, reverify, normalize). The two sides must be same-family; cross-family is refused with 400. `?from=<compare job>` starts a fresh compare with that job's configuration; `?resume_from=` continues an interrupted one. Returns the master's job descriptor (201). |
| POST /api/v1/diff-sync | Starts a sync job (`owl-migrate diff sync` worker) applying a finished compare's differences. Body: `{source: <compare job id>, to: right|left|merge, selection: {all} or {tables: [{table, types?, row_ids?, direction?}]}, conflict?, newer_column?, allow_delete?, sql?, batch?, on_error?, no_recheck?, no_backup?, disable_constraints?, disable_triggers?, pending_only?}`. The plan is resolved before the worker starts (400 with the reason when the selection yields nothing); only one sync per compare may run at a time (409). Safeguards come from this request, never from the compare's stored config. `?resume_from=<sync job>` repeats what that job was started with. |
| GET /api/v1/diff/{job} | A compare job's report: `{job (config stripped), ready, left, right, status, totals, tables: [summary + sync_counts], sync_jobs, continuations}`. `ready=false` until the worker has written diff.db. |
| GET /api/v1/diff/{job}/table | One table's drill-down: `?table=SCHEMA.TABLE` → outcome, compared columns (left/right spelling, logical type, role), structural issues, sync counts. |
| GET /api/v1/diff/{job}/rows | One page of a table's stored row differences: `?table=&type=ONLY_LEFT,ONLY_RIGHT,MODIFIED&sync_status=PENDING..FAILED&q=&limit=1..1000&offset=` → `{rows, total, limit, offset}`. |
| GET /api/v1/diff/{job}/sync/history | The compare's sync audit trail (`?limit=1..5000`). |
| POST /api/v1/diff/{job}/sync/preview | Resolves what a sync would do without touching a database: `{plan: {selected, inserts, updates, deletes, skipped_deletes, tables[]}, to, left, right}`. |
| GET /api/v1/diff/{job}/report/download | Streams a report (`?format=html|json|csv|xlsx|rows`; `rows` is the per-row CSV). A format the compare did not write is exported from diff.db on the spot. 409 while the compare runs. |
| GET /api/v1/scenarios | Returns the available scenarios and DSN examples. |
| GET /api/v1/scenarios/{name} | Returns the schema for one scenario. 404 if unknown. |
| POST /api/v1/scenarios/{name}/build | Builds a config from submitted form values; optional `save` makes it the active config. Resolves `datasource:<name>` references server-side. |
| GET /api/v1/datasources | Lists reusable data sources (name, type, schema, remark, updated). Never returns the DSN. |
| GET /api/v1/datasources/{name} | Returns one profile plus its decomposed `fields` (username, host, port, database, extra) and `password_set`. The password value itself is never returned. |
| POST /api/v1/datasources | Creates/replaces a data source; the DSN is encrypted at rest. Accepts either `dsn` (raw) or `fields` (structured). |
| PUT /api/v1/datasources/{name} | Updates a data source; an empty `dsn` or a `fields.password` blank keeps the stored secret. |
| DELETE /api/v1/datasources/{name} | Removes a data source. |
| POST /api/v1/datasources/{name}/pick | Returns a data source's type + schema and its `datasource:<name>` ref for filling a config form. Never returns the DSN. |
| POST /api/v1/ddl/generate | Generates DDL files from the loaded metadata; optional `no_quote_identifiers`. Returns files + output dir. |
| GET /api/v1/ddl/download | Downloads the newest recorded DDL output as a zip. |
| POST /api/v1/select/generate | Generates paginated SELECT files; optional `batch_method`, `page_size`, `no_quote_identifiers`. |
| GET /api/v1/select/download | Downloads the newest recorded SELECT output as a zip. |
| POST /api/v1/insert/generate | Generates INSERT SQL from CSV data; optional `batch_size`, `truncate`, `no_quote_identifiers`. |
| GET /api/v1/insert/download | Downloads the newest recorded INSERT output as a zip. |
| GET /api/v1/metadata/validate | Validates loaded metadata and returns JSON `{"count": N, "errors": [{"severity": ..., "message": ...}]}`. |
| GET /api/v1/metadata/tables/{schema}/{table} | Returns one table's columns, PKs, and indexes. 404 if unknown. |
| POST /api/v1/metadata/export | Extracts live metadata from `source` to `csv`/`xlsx`/`sql` files with an optional `scope` filter. |
| GET /api/v1/metadata/export/download | Downloads the newest recorded metadata export as a zip. |
| POST /api/v1/export/offline | Converts local CSV (`data_dir`) or XLSX (`xlsx_path`) data into the target format. |
| GET /api/v1/export/offline/download | Downloads the newest recorded offline export as a zip. |
| GET /api/v1/show-query | Returns resolved metadata extraction SQL, fallback SQL, binds, and IR mappings from the effective YAML profile; `?dialect=` required, optional `?object_type=`. |
| GET /api/v1/agent/settings | Returns persistent global Agent environment settings (`jars_dir`, `agent_jar`, `java_home`, defaults under `~/.owl/migrate/agent.yaml`). |
| PUT /api/v1/agent/settings | Saves global Agent settings and syncs `s.cfg.Agent`. |
| POST /api/v1/agent/ensure-jar | Ensures `owl-agent.jar` is present (downloads from configured/default mirror if missing) and returns its resolved path. |
| GET /api/v1/agent/jars | Lists `.jar` files in `jars_dir` with size, mtime, and matched database types (`matched_types`). |
| POST /api/v1/agent/jars | Multipart upload of a JDBC driver `.jar` into `jars_dir` (validates `.jar` suffix, ZIP `PK` magic bytes, size limit, and path safety). |
| DELETE /api/v1/agent/jars/{filename} | Removes a driver `.jar` from `jars_dir`. |
| GET /api/v1/profiles | Lists all built-in, overridden, and custom YAML metadata profiles (with `source`: `builtin` / `override` / `custom`, `family`, `has_jdbc`, `supported_objects`). |
| GET /api/v1/profiles/ir-schema | Returns the canonical 13-object `SchemaModel` IR field dictionary (used by YAML validation and the Web `#/drivers` cheat sheet). |
| GET /api/v1/profiles/{name} | Returns the raw & resolved/merged YAML of a single profile. |
| PUT /api/v1/profiles/{name} | Validates and persists a profile override or new custom DB profile under `~/.owl/migrate/profiles/{name}.yaml`, hot-reloading `extractor`, `owljdbc`, and `dsnfields`. |
| DELETE /api/v1/profiles/{name} | Deletes a custom profile or resets a built-in profile override back to embedded defaults. |
| POST /api/v1/profiles/{name}/dry-run | Live-tests a single metadata object query (optionally with unsaved `draft_yaml`) against a datasource or ad-hoc connection; returns `resolved_channel`, executed SQL, `used_fallback`, elapsed ms, raw columns/rows, and mapped canonical IR JSON. |

### Non-API routes (served for the Web UI, not part of the JSON contract)

| Method & path | Purpose |
|---|---|
| GET / | The SPA shell (since the Phase-3 cutover; the SSR page set was removed). |
| GET /ui | Same SPA shell (alias). |
| GET /static/ | Static assets (app.js kernel, style.css, SPA views). |
| GET /docs | Redirects to `/docs/`. |
| GET /docs/ | The docs portal (from `docs-site/` or embedded). |

## Path parameters

`{id}`, `{name}`, `{schema}`, and `{table}` are path segments. `{name}` is
sanitized before use (path components and YAML/JSON extensions stripped) and
resolved strictly inside the config library directory; attempts outside it
return 400 `invalid config name`. For data sources the same `{name}` rule
applies, resolved strictly inside `~/.owl/migrate/datasources/`.

## Job lifecycle

Jobs run in the background through the master IPC server. Progress is
observable via `GET /api/v1/jobs/{id}/events`,
`GET /api/v1/jobs/{id}/checkpoints`, and the `/api/v1/jobs/{id}/ws` WebSocket.
Cancellation is `DELETE /api/v1/jobs/{id}`. Sql-out migration SQL is available
from `GET /api/v1/jobs/{id}/output` and
`GET /api/v1/jobs/{id}/output/download` once the job reaches `completed`.
