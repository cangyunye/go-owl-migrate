# Data Sources (数据源)

Status: available in `owl-migrate serve` web mode. **Web-only** — a data source is
a named, reusable database connection profile that the config page can fill in
with one click instead of retyping a DSN. It has no effect on the CLI or the
migration engine.

## What it solves

Every config scenario (`migrate`, `export`, `import`, `gen-select`, …) declares
its own `source_dsn`/`target_dsn` fields, so switching scenarios means retyping
the same connection string. A data source is a finer-grained unit than the
[config library](config.md): instead of a whole scenario config, it captures just
one connection — `{type, schema, dsn}` plus how to reach it (`channel`,
`compat_mode`, optional `agent_jars_dir`) — and can be referenced by any
scenario, the metadata pages, and the YAML profile dry-run panel.

Two levels of re-use coexist:

| Unit | Granularity | Reused across | Still needed |
|---|---|---|---|
| Config library (`configs/`) | one whole scenario YAML | a specific job | full config round-trip, offline CLI |
| Data source (`datasources/`) | one connection profile | all scenarios | retyping DSNs |

## User guide (Web UI)

1. Open the **数据源** page (sidebar → 准备 · 数据源) and click **新建数据源**.
2. Fill `名称`, `数据库类型`, `Schema`, the connection, optional `备注`, then
   `保存`. The DSN is **encrypted at rest**; the list and detail never show it.
   - The dialog assembles the DSN from structured fields by default —
     `主机 / 端口 / 用户名 / 密码 / 数据库名`, plus `租户名` / `集群名
     (OBProxy)` for OceanBase and `连接参数` for extras. Switching the database
     type updates the default port unless you typed one; user, password and
     database name are percent-encoded for URL-style DSNs. (The config page uses
     the same dialog.)
   - Tick `直接填写原始 DSN / JDBC URL` to paste a raw DSN instead (needed for
     TimesTen and custom `kv` / JDBC-URL data sources); a per-type format example
     is shown under the field.
   - The type list comes from `/api/v1/capabilities`: built-in dialects are
     grouped (常用标准库 / 国产与复合方言 / JDBC Agent 扩展与自定义库), and
     databases you registered as YAML profiles appear as well.
3. Pick the **连接通道**: `auto`（推荐：优先原生驱动，缺失自动切 Agent JDBC）,
   `native`（仅 Go 原生驱动，零 JVM） or `agent`（强制走 JDBC sidecar）. The
   page shows a guidance card for the chosen type — whether its native driver is
   compiled into this binary (and which `-tags` would add it), and when the
   agent path will be used, whether Java, `owl-agent.jar` and the vendor JDBC
   jar are present, with a link to **驱动与方案** to upload a missing jar.
   Agent-only databases (达梦 `dm`、金仓、TimesTen、自定义库) must use `auto` or
   `agent`.
4. For OceanBase / GoldenDB you may set `租户兼容模式` (`mysql` / `oracle`); leave
   it on 自动探测 unless the probe cannot connect. `专属 Agent JAR 目录` overrides
   the global jar directory for this connection only.
5. Click **测试连接** before saving if you like: it uses the form's current channel
   and JAR directory (no save needed), reports which channel was actually used
   (`resolved_channel`) and a troubleshooting hint on failure.
6. Go to the **配置** page. Next to any 源/目标 DSN field click **从数据源选择**.
7. In the modal pick a data source and click **应用**. The form fills the
   `类型` + `Schema` (+ channel / compat mode) and places a `datasource:<name>`
   reference into the DSN field.
8. Save or preview as usual — the server resolves the reference, and the live
   preview shows a **masked** DSN (`u:******@…`) so the password never hits the
   browser. The saved config on disk holds the **real** DSN, so it remains
   offline-usable with the CLI.

> Notes
> - Picking a source is a **snapshot**: it copies the connection into the form.
>   Editing or deleting a later data source does not change an already-built
>   config.
> - `名称` is the reference key. Rename = create a new profile and delete the old.
> - Editing a profile with an empty DSN (or a blank password in the structured
>   dialog) keeps the previously stored secret.
> - On the config page you can also save a filled connection directly as a data
>   source: click **存为数据源** next to a DSN field, type a name, and confirm.
>   A DSN that already came from a data source (a `datasource:<name>` reference)
>   is skipped to avoid saving a literal reference.

## Developer guide

### Storage layout

```
~/.owl/migrate/
  .ds_key                       # AES-256 key (0600), auto-generated; or OWL_MIGRATE_DS_KEY
  datasources/
    <name>.yaml                 # one profile per file
```

A profile file looks like:

```yaml
name: prod-oracle
type: oracle
schema: SCOTT
dsn: enc:v1:<base64(nonce||ciphertext)>
channel: auto                   # optional: auto | native | agent (omitted = auto)
remark: production
created: "2026-08-27T00:00:00+08:00"
updated: "2026-08-27T00:00:00+08:00"
```

`compat_mode` (`mysql` | `oracle`) and `agent_jars_dir` are also stored when set;
all three are optional so profiles written by older versions keep loading.

The `dsn` field is AES-256-GCM ciphertext with the `enc:v1:` prefix. Read and
write paths are:

- `List` — reads every `*.yaml`, returns `Info{name,type,schema,channel,
  compat_mode,agent_jars_dir,remark,updated}`, **no DSN**, sorted newest-first.
- `Put` — accepts a plaintext DSN or structured `fields`; encrypts it, or stores
  a value verbatim if it already carries the `enc:v1:` prefix (never
  double-encrypts); an empty DSN on update keeps the existing ciphertext.
- `Resolve` — decrypts the DSN and returns the full record.
- `Delete` — removes the file (no error if absent).

### Encryption (`internal/dscrypto`)

The key is resolved in this priority:

1. `OWL_MIGRATE_DS_KEY` env var (hex or base64, 32 bytes).
2. `~/.owl/migrate/.ds_key` (32 raw bytes), generated with a CSPRNG on first use,
   written `0600`.

Key loading and the vault are lazy (created on the first data-source request),
so a server that never touches data sources stays hermetic and never creates the
key file.

### Backend pieces

| File | Responsibility |
|---|---|
| `internal/dscrypto/vault.go` | AES-GCM `Encrypt`/`Decrypt`, key bootstrap + env override |
| `internal/datasource/datasource.go` | `Record`/`Info`/`Store` — CRUD, at-rest encryption, ref helpers |
| `internal/server/serve/datasources.go` | HTTP handlers |
| `internal/server/serve/scenarios.go` | resolves refs + masks the preview in `handleBuildScenarioConfig` |
| `internal/server/serve/server.go` | `DataSourcesDir` config, lazy `dsStore()`, route registration |

### API

See [api-contract.md](api-contract.md). Summary:

| Method & path | Purpose |
|---|---|
| `GET /api/v1/datasources` | list (no DSN) |
| `GET /api/v1/datasources/{name}` | one profile + decomposed `fields` (username, host, port, database, extra) + `password_set`; never the password |
| `POST /api/v1/datasources` | create / replace; accepts `dsn` (raw) or `fields` (structured), plus `channel` / `compat_mode` / `agent_jars_dir` |
| `PUT /api/v1/datasources/{name}` | update; empty `dsn` or blank `fields.password` keeps the stored secret |
| `DELETE /api/v1/datasources/{name}` | delete |
| `POST /api/v1/datasources/{name}/pick` | type + schema + channel + compat mode + `ref`, never DSN |
| `POST /api/v1/conn/test` | test a connection as the form currently holds it (`type`, `dsn` or `datasource:<name>` ref, `channel`, `compat_mode`, unsaved `agent_jars_dir`); returns `resolved_channel` and a failure `hint` |
| `POST /api/v1/scenarios/{name}/build` | resolves `datasource:<name>` refs, masks preview |

### Ref resolution & masking flow

The config form never sees the stored DSN. Instead it writes a reference:

- On pick, the frontend calls `POST /api/v1/datasources/{name}/pick`, gets
  `{type, schema, channel, compat_mode, ref:"datasource:<name>"}`, fills those
  form fields, and sets the DSN field to `ref`.
- `handleBuildScenarioConfig` sees a DSN value with the `datasource:` prefix
  (`datasource.IsRef`), calls `store.Resolve(name)`, substitutes the real DSN
  into `cfg.Source.DSN` / `cfg.Target.DSN`, and carries the profile's channel /
  compat mode / jar directory when the form left them blank.
- The resolved fields are tracked, and the returned preview (`config` map and
  `yaml`) has those DSNs masked via `config.MaskDSN`.
- `save: true` persists the **unmasked** config to disk, so the CLI gets a real
  DSN. The browser only ever sees masked/reference forms.

### Security model

- At-rest: DSN is encrypted; the key is server-side only, never exposed.
- On the wire: list/pick never return the DSN or ciphertext.
- In the browser: the picker stores a reference; the preview is masked.
- Boundary: this protects against *passive* disk/`/api` reads. Because the key
  file lives on the server, a process with filesystem access can still read it —
  the same trust boundary as any server-side key.

### Tests

```
go test ./internal/dscrypto/...    # round-trip, nonce, key file, env override
go test ./internal/datasource/...  # at-rest encryption, resolve round-trip, list hides DSN
go test ./internal/server/serve/... -run 'DataSource'  # CRUD, pick, ref build + masking, stale ref 400
```

### Dev loop (docs / release)

- `docs/data-sources.md` is the canonical page. It is linked from
  `docs/index.md` and registered in `docs-site/index.html` (`DOCS` + `web`
  category).
- In dev, `/docs` serves `docs-site/` live (symlinked `docs/`), so edits appear
  without rebuilding.
- For a release binary, `make web/docsite` stages the portal plus every
  markdown file under `docs/` (subdirectories included) into `web/docsite/`
  (embedded). `git restore web/docsite/` before committing the generated copies.
