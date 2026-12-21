package service

import (
	"fmt"
	"sort"
	"strings"

	"github.com/cangyunye/owljdbc"

	"github.com/cangyunye/go-owl-migrate/internal/config"
)

// FieldCond makes a field visible only when another field equals a value
// (Value) or is one of several values (Values). Values takes precedence over
// Value when both are set.
type FieldCond struct {
	Field  string   `json:"field"`
	Value  string   `json:"value,omitempty"`
	Values []string `json:"values,omitempty"`
}

// Field describes a single form input for a scenario config page.
type Field struct {
	Name        string     `json:"name"`
	Label       string     `json:"label"`
	Type        string     `json:"type"` // select | text | password
	Options     []string   `json:"options,omitempty"`
	Default     string     `json:"default,omitempty"`
	Help        string     `json:"help,omitempty"`
	Placeholder string     `json:"placeholder,omitempty"`
	Required    bool       `json:"required,omitempty"`
	ShowWhen    *FieldCond `json:"show_when,omitempty"`
}

// Scenario is a config template matching one `owl-migrate init --scenario`.
type Scenario struct {
	Name        string  `json:"name"`
	Label       string  `json:"label"`
	Description string  `json:"description"`
	Command     string  `json:"command"`
	Fields      []Field `json:"fields"`
}

func dialectOptions() []string {
	seen := make(map[string]bool, len(config.ValidDialects))
	keys := make([]string, 0, len(config.ValidDialects))
	for k := range config.ValidDialects {
		keys = append(keys, k)
		seen[k] = true
	}
	// owljdbc.profiles 注册的外部类型(内置没有的)追加进下拉,保证
	// 配置化注册的类型在 Web 表单可直接选择。
	for _, t := range owljdbc.ProfileTypes() {
		if !seen[t] {
			keys = append(keys, t)
			seen[t] = true
		}
	}
	sort.Strings(keys)
	return keys
}

// DSN family keys classify dialects by connection shape, not wire protocol:
// they decide which structured login fields are offered and how the DSN is
// assembled in the UI.
const (
	familyMySQL           = "mysql"
	familyOracle          = "oracle"
	familyPostgres        = "postgres"
	familyOceanBaseMySQL  = "oceanbase-mysql"
	familyOceanBaseOracle = "oceanbase-oracle"
	familyFile            = "file"
)

// DSNFamilyMeta describes the structured connection fields for a DSN family,
// plus the template used to assemble a DSN from those fields. {key} tokens in
// Builder are replaced by the corresponding connection field value.
type DSNFamilyMeta struct {
	DBLabel       string `json:"db_label"`              // label for the database component (dbname/service/tenant)
	DBPlaceholder string `json:"db_placeholder"`        // placeholder for the database component
	Port          string `json:"port"`                  // default port shown as placeholder
	Builder       string `json:"builder"`               // DSN assembly template
	HasCluster    bool   `json:"has_cluster,omitempty"` // OceanBase optional cluster
	HasTenant     bool   `json:"has_tenant,omitempty"`  // OceanBase MySQL: tenant/cluster fold into the username
	URLStyle      bool   `json:"url_style"`             // assemble as URL (user/password/db need encoding)
}

func srcType() Field {
	return Field{Name: "source_type", Label: "源数据库类型", Type: "select", Options: dialectOptions(), Default: "mysql", Required: true}
}
func srcDSN() Field {
	return Field{Name: "source_dsn", Label: "源数据库 DSN", Type: "text", Required: true,
		Placeholder: "点击「结构化填写」或粘贴连接串"}
}
func srcSchema() Field {
	return Field{Name: "source_schema", Label: "源 schema", Type: "text", Help: "Oracle: 用户名；MySQL: 库名；PG: schema 名"}
}
func tgtType() Field {
	return Field{Name: "target_type", Label: "目标数据库类型", Type: "select", Options: dialectOptions(), Default: "postgres", Required: true}
}
func tgtDSN() Field {
	return Field{Name: "target_dsn", Label: "目标数据库 DSN", Type: "text", Placeholder: "点击「结构化填写」或粘贴连接串"}
}

// channelField 选择数据库连接通道：native=原生 Go 驱动（与旧版行为一致）；
// auto=native 优先，本二进制没有该类型驱动（未编译/不存在）时自动走 owljdbc
// agent（JVM sidecar），连接失败不静默回退；agent=强制 agent 通道。
func channelField(prefix, label string) Field {
	return Field{Name: prefix + "_channel", Label: label, Type: "select",
		Options: []string{"auto", "native", "agent"}, Default: "auto",
		Help: "auto：有 native 驱动走 native，没有则自动走 agent；native：仅原生驱动；agent：仅 JVM sidecar（需 agent jar，首次使用自动从 release 下载，无网络时按提示手动放置）"}
}

func srcChannel() Field { return channelField("source", "源连接通道") }
func tgtChannel() Field { return channelField("target", "目标连接通道") }

// agentJarsDir 是全局 agent 段的 jar 检索目录：owl-agent.jar 与各数据库驱动
// jar 都从这里找；留空则在进程工作目录检索。
func agentJarsDir() Field {
	return Field{Name: "agent_jars_dir", Label: "Agent jar 目录（可选）", Type: "text",
		Placeholder: "如 ./jars；留空 = 当前目录",
		Help:        "owl-agent.jar 与驱动 jar 的检索目录；owl-agent.jar 缺失时首次连接会自动下载"}
}

// dsnFamily returns the connection family for a dialect, mirroring what the
// DSN format example in DSNExamples() implies.
func dsnFamily(dialect string) string {
	d := strings.ToLower(strings.TrimSpace(dialect))
	switch d {
	case "oracle", "goldendb-oracle", "dm", "dameng":
		return familyOracle
	case "goldendb", "goldendb-mysql", "mysql", "mariadb":
		return familyMySQL
	case "oceanbase-oracle":
		return familyOceanBaseOracle
	case "oceanbase", "oceanbase-mysql":
		return familyOceanBaseMySQL
	case "postgres", "postgresql", "opengaussdb", "opengaussdb-mysql", "opengaussdb-oracle",
		"panweidb", "panweidb-mysql", "panweidb-oracle", "kingbase":
		return familyPostgres
	case "sqlite3", "duckdb":
		return familyFile
	default:
		switch owljdbc.ProfileFamily(d) {
		case "oracle":
			return familyOracle
		case "mysql":
			return familyMySQL
		case "postgres":
			return familyPostgres
		}
		return ""
	}
}

// dsnFamilyMeta returns per-family connection metadata, ordered for stable
// display. The database/Build labels mirror DSNExamples() and cmd/init.go.
func dsnFamilyMeta() map[string]DSNFamilyMeta {
	return map[string]DSNFamilyMeta{
		familyMySQL: {
			DBLabel:       "数据库名",
			DBPlaceholder: "例如: mydb",
			Port:          "3306",
			Builder:       "{user}:{password}@tcp({host}:{port})/{db}",
			URLStyle:      true,
		},
		familyOracle: {
			DBLabel:       "服务名",
			DBPlaceholder: "例如: XEPDB1（或 ORCL）",
			Port:          "1521",
			Builder:       "oracle://{user}:{password}@{host}:{port}/{db}",
			URLStyle:      true,
		},
		familyPostgres: {
			DBLabel:       "数据库名",
			DBPlaceholder: "例如: mydb",
			Port:          "5432",
			Builder:       "host={host} port={port} user={user} password={password} dbname={db} sslmode=disable",
		},
		familyOceanBaseMySQL: {
			DBLabel:       "数据库名（租户库）",
			DBPlaceholder: "例如: test_db（租户内库名）",
			Port:          "2881",
			Builder:       "{user}:{password}@tcp({host}:{port})/{db}",
			HasCluster:    true,
			HasTenant:     true,
			URLStyle:      true,
		},
		familyOceanBaseOracle: {
			DBLabel:       "库/Schema",
			DBPlaceholder: "例如: oracle_tenant（或租户内 schema）",
			Port:          "2881",
			Builder:       "oceanbase-oracle://{user}:{password}@{host}:{port}/{db}",
			HasCluster:    true,
			HasTenant:     true,
			URLStyle:      true,
		},
		familyFile: {
			DBLabel:       "数据库文件",
			DBPlaceholder: "例如: /path/to/database.db",
		},
	}
}

// DSNFamilies maps each dialect (built-in and owljdbc profiles) to its connection family.
func DSNFamilies() map[string]string {
	out := map[string]string{}
	for k := range config.ValidDialects {
		if f := dsnFamily(k); f != "" {
			out[k] = f
		}
	}
	for _, t := range owljdbc.ProfileTypes() {
		if _, exists := out[t]; !exists {
			if f := dsnFamily(t); f != "" {
				out[t] = f
			}
		}
	}
	return out
}

// DSNComponentMeta returns per-family structured connection metadata.
func DSNComponentMeta() map[string]DSNFamilyMeta {
	return dsnFamilyMeta()
}
func tgtSchema() Field {
	return Field{Name: "target_schema", Label: "目标 schema", Type: "text", Help: "留空则与源 schema 相同"}
}
func tablesField() Field {
	return Field{Name: "tables", Label: "迁移的表", Type: "text", Default: "*", Help: "逗号分隔多个表名，* 表示全部"}
}
func metaType() Field {
	// 默认 database：意图驱动的迁移是"连上源库就抽取"，csv/xlsx 是离线导入
	// 的高级选项——让用户先回答实现细节会把样例元数据误配到真实源库上。
	return Field{Name: "metadata_type", Label: "元数据来源", Type: "select", Options: []string{"csv", "xlsx", "database"}, Default: "database", Required: true,
		Help: "选 database 则从下方源库实时抽取表结构；csv/xlsx 用于离线元数据导入"}
}
func schemaMappingField() Field {
	return Field{Name: "schema_mapping", Label: "Schema 映射", Type: "text",
		Help: "源 schema 重命名到目标 schema，格式 源:目标，多个用逗号分隔，如 SCOTT:public,HR:hr。留空则不改名"}
}
func csvPath() Field {
	return Field{Name: "csv_path", Label: "CSV 元数据目录", Type: "text", Default: "",
		Help:     "注意：仓库自带的 ./testdata/csv/ 是 SCOTT(Oracle) 演示元数据，与 MySQL 等其他源不一致，预检会拦截",
		ShowWhen: &FieldCond{Field: "metadata_type", Value: "csv"}}
}
func xlsxPath() Field {
	return Field{Name: "xlsx_path", Label: "XLSX 文件路径", Type: "text", Default: "./metadata/schema.xlsx", ShowWhen: &FieldCond{Field: "metadata_type", Value: "xlsx"}}
}
func dbSourceFields() []Field {
	return []Field{
		withCond(srcType(), "metadata_type", "database"),
		withCond(srcDSN(), "metadata_type", "database"),
		withCond(srcSchema(), "metadata_type", "database"),
		withCond(srcChannel(), "metadata_type", "database"),
		withCond(agentJarsDir(), "metadata_type", "database"),
	}
}

func truncateBeforeField() Field {
	return Field{
		Name:    "truncate_before",
		Label:   "导入前清空目标表 (TRUNCATE)",
		Type:    "select",
		Options: []string{"true", "false"},
		Default: "true",
		Help:    "⚠️ true 会在导入前 TRUNCATE 目标表（被外键阻断时回退 DELETE）；如需追加写入请选 false",
	}
}

func exportFormatField() Field {
	return Field{
		Name:    "export_format",
		Label:   "导出文件格式",
		Type:    "select",
		Options: []string{"csv", "sql", "xlsx", "tsv"},
		Default: "csv",
		Help:    "csv（默认，适合导入与大数据量）/ sql（INSERT 语句）/ xlsx（Excel）/ tsv（制表符分隔）",
	}
}

func exportBatchMethodField() Field {
	return Field{
		Name:    "export_batch_method",
		Label:   "分页方式",
		Type:    "select",
		Options: []string{"cursor", "offset"},
		Default: "cursor",
		Help:    "cursor（主键游标分页，性能最佳）；GoldenDB 等分布式代理若对复合主键游标报错可改用 offset",
	}
}

func compatModeField(prefix, label string) Field {
	return Field{
		Name:    prefix + "_compat_mode",
		Label:   label,
		Type:    "select",
		Options: []string{"", "mysql", "oracle"},
		Default: "",
		Help:    "仅 OceanBase / GoldenDB 等双模式库需要：留空自动探测，或显式声明 mysql / oracle",
		ShowWhen: &FieldCond{
			Field:  prefix + "_type",
			Values: []string{"oceanbase", "oceanbase-mysql", "oceanbase-oracle", "goldendb", "goldendb-mysql", "goldendb-oracle"},
		},
	}
}

func withCond(f Field, field, value string) Field {
	f.ShowWhen = &FieldCond{Field: field, Value: value}
	return f
}

// ScenarioSchemas returns every config scenario, mirroring `init --scenario`.
func ScenarioSchemas() []Scenario {
	return []Scenario{
		{
			Name: "migrate", Label: "完整迁移", Command: "owl-migrate migrate",
			Description: "源库 → 导出 CSV → 目标库，端到端自动完成",
			Fields: []Field{
				metaType(), csvPath(), xlsxPath(),
				srcType(), srcDSN(), srcSchema(), srcChannel(), compatModeField("source", "源兼容模式（可选）"), tablesField(),
				tgtType(), tgtDSN(), tgtSchema(), tgtChannel(), compatModeField("target", "目标兼容模式（可选）"), schemaMappingField(),
				truncateBeforeField(), exportBatchMethodField(), agentJarsDir(),
			},
		},
		{
			Name: "export-ddl", Label: "生成 DDL", Command: "owl-migrate export ddl",
			Description: "从元数据生成目标库建表语句",
			Fields: append([]Field{metaType(), csvPath(), xlsxPath()},
				append(dbSourceFields(), tablesField(), tgtType(), schemaMappingField())...),
		},
		{
			Name: "gen-select", Label: "生成 SELECT", Command: "owl-migrate gen-select",
			Description: "生成分页查询语句用于手动导出",
			Fields: append([]Field{metaType(), csvPath(), xlsxPath()},
				append(dbSourceFields(), tablesField(), tgtType())...),
		},
		{
			Name: "export", Label: "导出数据", Command: "owl-migrate export data",
			Description: "从源库导出 CSV / SQL / XLSX / TSV 文件",
			Fields:      []Field{srcType(), srcDSN(), srcSchema(), srcChannel(), compatModeField("source", "源兼容模式（可选）"), tablesField(), exportFormatField(), exportBatchMethodField(), agentJarsDir()},
		},
		{
			Name: "import", Label: "导入数据", Command: "owl-migrate import",
			Description: "将 CSV 文件导入目标数据库",
			Fields: []Field{
				{Name: "data_dir", Label: "CSV 数据目录", Type: "text", Default: "./output/data/", Required: true},
				tgtType(), withCondRequired(tgtDSN()), tgtSchema(), tgtChannel(), compatModeField("target", "目标兼容模式（可选）"), truncateBeforeField(), agentJarsDir(),
			},
		},
		{
			Name: "export-insert", Label: "生成 INSERT", Command: "owl-migrate export insert",
			Description: "从 CSV 数据生成 INSERT SQL 文件",
			Fields: []Field{
				{Name: "metadata_type", Label: "数据来源", Type: "select", Options: []string{"csv", "xlsx"}, Default: "csv", Required: true},
				xlsxPath(),
				{Name: "data_output_dir", Label: "数据输出目录", Type: "text", Default: "./output/data/", ShowWhen: &FieldCond{Field: "metadata_type", Value: "xlsx"}},
				tgtType(),
			},
		},
		{
			Name: "export-metadata", Label: "导出元数据", Command: "owl-migrate export-metadata",
			Description: "从源库抽取表结构元数据",
			Fields: []Field{
				srcType(), srcDSN(), srcSchema(), srcChannel(), compatModeField("source", "源兼容模式（可选）"),
				{Name: "format", Label: "输出格式", Type: "select", Options: []string{"csv", "xlsx", "sql"}, Default: "csv"},
				agentJarsDir(),
			},
		},
		{
			Name: "validate", Label: "校验配置", Command: "owl-migrate validate",
			Description: "校验元数据与配置的正确性",
			Fields: append([]Field{metaType(), csvPath(), xlsxPath()},
				append(dbSourceFields(), tgtType(), schemaMappingField())...),
		},
	}
}

func withCondRequired(f Field) Field {
	f.Required = true
	return f
}

// ScenarioSchema looks up a single scenario by name.
func ScenarioSchema(name string) (Scenario, bool) {
	for _, s := range ScenarioSchemas() {
		if s.Name == name {
			return s, true
		}
	}
	return Scenario{}, false
}

// DSNExamples returns a per-dialect DSN format hint, mirroring init's dsnExample.
func DSNExamples() map[string]string {
	return map[string]string{
		"oracle":           "oracle://user:pass@host:1521/service_name",
		"goldendb-oracle":  "oracle://user:pass@host:1521/service_name",
		"oceanbase-oracle": "oceanbase-oracle://sys@tenant:pass@host:2881/db (直连 OBServer 无需集群) or oceanbase-oracle://sys@tenant#cluster:pass@host:2883/db (OBProxy 多集群必填) or oracle://user:pass@host:2883/service (TNS)",
		"panweidb-oracle":  "host=127.0.0.1 port=5432 user=postgres password=secret dbname=mydb sslmode=disable",
		"mysql":            "user:pass@tcp(host:3306)/dbname?charset=utf8mb4",
		"goldendb":         "user:pass@tcp(host:3306)/dbname?charset=utf8mb4",
		"goldendb-mysql":   "user:pass@tcp(host:3306)/dbname?charset=utf8mb4",
		"oceanbase-mysql":  "user@tenant:pass@tcp(host:2881)/dbname (MySQL mode; 用户名须带租户, 如 root@test; 2883 走 OBProxy)",
		"panweidb-mysql":   "host=127.0.0.1 port=5432 user=postgres password=secret dbname=mydb sslmode=disable",
		"postgres":         "host=127.0.0.1 port=5432 user=postgres password=secret dbname=mydb sslmode=disable",
		"postgresql":       "host=127.0.0.1 port=5432 user=postgres password=secret dbname=mydb sslmode=disable",
		"opengaussdb":      "host=127.0.0.1 port=5432 user=postgres password=secret dbname=mydb sslmode=disable",
		"panweidb":         "host=127.0.0.1 port=5432 user=postgres password=secret dbname=mydb sslmode=disable",
		"oceanbase":        "user@tenant:pass@tcp(host:2881)/dbname (OceanBase MySQL mode; 用户名须带租户如 root@test; Oracle tenants: use type oceanbase-oracle)",
		"sqlite3":          "/path/to/database.db",
		"duckdb":           "/path/to/database.db",
	}
}

// BuildScenarioConfig builds a Config from submitted form values for a
// scenario. The struct literals mirror the builders in cmd/init.go so the
// web UI produces exactly what `owl-migrate init` would.
func BuildScenarioConfig(name string, v map[string]string) (*config.Config, error) {
	return MergeScenarioConfig(nil, name, v)
}

// MergeScenarioConfig builds a scenario Config and preserves advanced YAML
// fields from base that are not directly modeled by the scenario form (such as
// owljdbc.profiles, export.filters, export.columns, ddl.type_overrides,
// ddl.column_types, agent.java_home/agent_jar, metadata.profile, ai, online,
// extensions, and pool/timeout tuning), preventing silent config loss when
// operators edit tables or basic form fields in the Web UI.
func MergeScenarioConfig(base *config.Config, name string, v map[string]string) (*config.Config, error) {
	var cfg *config.Config
	switch name {
	case "migrate":
		cfg = buildMigrateCfg(v)
	case "export-ddl", "validate":
		cfg = buildDDLCfg(v)
	case "gen-select":
		cfg = buildSelectCfg(v)
	case "export":
		cfg = buildExportCfg(v)
	case "import":
		cfg = buildImportCfg(v)
	case "export-insert":
		cfg = buildInsertCfg(v)
	case "export-metadata":
		cfg = buildExportMetadataCfg(v)
	default:
		return nil, fmt.Errorf("unknown scenario %q", name)
	}
	if base != nil {
		preserveUnmodeledFields(cfg, base, v)
	}
	return cfg, nil
}

func preserveUnmodeledFields(dst, base *config.Config, v map[string]string) {
	if base.General.LogLevel != "" && dst.General.LogLevel == "info" {
		dst.General.LogLevel = base.General.LogLevel
	}
	if base.General.LogFile != "" {
		dst.General.LogFile = base.General.LogFile
	}
	if base.General.LogFormat != "" {
		dst.General.LogFormat = base.General.LogFormat
	}
	if base.Metadata.Profile != "" && dst.Metadata.Profile == "" {
		dst.Metadata.Profile = base.Metadata.Profile
	}
	if len(base.OwlJDBC.Profiles) > 0 {
		dst.OwlJDBC.Profiles = make(map[string]config.OwlJDBCProfileSpec, len(base.OwlJDBC.Profiles))
		for k, spec := range base.OwlJDBC.Profiles {
			dst.OwlJDBC.Profiles[k] = spec
		}
	}
	if dst.Agent.AgentJar == "" {
		dst.Agent.AgentJar = base.Agent.AgentJar
	}
	if dst.Agent.JavaHome == "" {
		dst.Agent.JavaHome = base.Agent.JavaHome
	}
	if len(dst.Agent.JvmOpts) == 0 {
		dst.Agent.JvmOpts = base.Agent.JvmOpts
	}
	if dst.Agent.JarsDir == "" && v["agent_jars_dir"] == "" {
		dst.Agent.JarsDir = base.Agent.JarsDir
	}
	if dst.Source.Agent.AgentJar == "" {
		dst.Source.Agent.AgentJar = dst.Agent.AgentJar
	}
	if dst.Source.Agent.JavaHome == "" {
		dst.Source.Agent.JavaHome = dst.Agent.JavaHome
	}
	if len(dst.Source.Agent.JvmOpts) == 0 {
		dst.Source.Agent.JvmOpts = dst.Agent.JvmOpts
	}
	if dst.Target.Agent.AgentJar == "" {
		dst.Target.Agent.AgentJar = dst.Agent.AgentJar
	}
	if dst.Target.Agent.JavaHome == "" {
		dst.Target.Agent.JavaHome = dst.Agent.JavaHome
	}
	if len(dst.Target.Agent.JvmOpts) == 0 {
		dst.Target.Agent.JvmOpts = dst.Agent.JvmOpts
	}
	if base.AI != (config.AIConfig{}) {
		dst.AI = base.AI
	}
	if len(base.Extensions) > 0 {
		dst.Extensions = base.Extensions
	}
	// Preserve an explicitly configured online section, but never propagate
	// applyOnlineDefaults-filled values: a plain migrate/export config saved
	// from the web must not grow an online: block out of nowhere.
	if dst.Online.IsZero() && !base.Online.IsZero() {
		dst.Online = base.Online
	}
	// The scenario forms have no diff fields either: a save from the web
	// must not erase the diff section the YAML or the diff view holds.
	if dst.Diff.IsZero() && !base.Diff.IsZero() {
		dst.Diff = base.Diff
	}
	// Preserve per-endpoint tuning (timeouts, pools, adapter)
	if dst.Source.Type != "" {
		if dst.Source.ConnectTimeout == "" {
			dst.Source.ConnectTimeout = base.Source.ConnectTimeout
		}
		if dst.Source.QueryTimeout == "" {
			dst.Source.QueryTimeout = base.Source.QueryTimeout
		}
		if dst.Source.Pool == (config.PoolConfig{}) {
			dst.Source.Pool = base.Source.Pool
		}
	}
	if dst.Target.Type != "" {
		if dst.Target.ConnectTimeout == "" {
			dst.Target.ConnectTimeout = base.Target.ConnectTimeout
		}
		if dst.Target.QueryTimeout == "" {
			dst.Target.QueryTimeout = base.Target.QueryTimeout
		}
		if dst.Target.Pool == (config.PoolConfig{}) {
			dst.Target.Pool = base.Target.Pool
		}
		if dst.Target.Adapter == "" {
			dst.Target.Adapter = base.Target.Adapter
		}
	}
	// Preserve advanced DDL rules
	if len(base.DDL.TypeOverrides) > 0 && len(dst.DDL.TypeOverrides) == 0 {
		dst.DDL.TypeOverrides = base.DDL.TypeOverrides
	}
	if len(base.DDL.ColumnTypes) > 0 && len(dst.DDL.ColumnTypes) == 0 {
		dst.DDL.ColumnTypes = base.DDL.ColumnTypes
	}
	if base.DDL.NoQuoteIdentifiers {
		dst.DDL.NoQuoteIdentifiers = true
	}
	if base.DDL.Partition.Migrate {
		dst.DDL.Partition = base.DDL.Partition
	}
	if len(base.DDL.TableFilter.Exclude.Glob) > 0 || len(base.DDL.TableFilter.Exclude.Regex) > 0 ||
		len(base.DDL.TableFilter.Exclude.Schemas) > 0 || len(base.DDL.TableFilter.Exclude.Tables) > 0 {
		dst.DDL.TableFilter.Exclude = base.DDL.TableFilter.Exclude
	}
	// Preserve advanced Export settings (filters, columns, custom output_dir/format if form omitted)
	if len(base.Export.Filters) > 0 && len(dst.Export.Filters) == 0 {
		dst.Export.Filters = base.Export.Filters
	}
	if base.Export.FiltersCheck != "" && dst.Export.FiltersCheck == "" {
		dst.Export.FiltersCheck = base.Export.FiltersCheck
	}
	if len(base.Export.Columns.Include) > 0 || len(base.Export.Columns.Rename) > 0 {
		dst.Export.Columns = base.Export.Columns
	}
	if _, hasFmt := v["export_format"]; !hasFmt && base.Export.Format != "" {
		dst.Export.Format = base.Export.Format
	}
	if _, hasMethod := v["export_batch_method"]; !hasMethod && base.Export.Batch.Method != "" {
		dst.Export.Batch.Method = base.Export.Batch.Method
	}
	if base.Export.OutputDir != "" && (dst.Export.OutputDir == "" || dst.Export.OutputDir == "./output/data/") {
		dst.Export.OutputDir = base.Export.OutputDir
	}
	// Preserve advanced Import settings when not explicitly overridden in form
	if _, hasTrunc := v["truncate_before"]; !hasTrunc {
		dst.Import.Target.TruncateBefore = base.Import.Target.TruncateBefore
	}
	if base.Import.Target.DisableConstraints {
		dst.Import.Target.DisableConstraints = true
	}
	if base.Import.Target.DisableTriggers {
		dst.Import.Target.DisableTriggers = true
	}
	if base.Import.Target.DropIndexes {
		dst.Import.Target.DropIndexes = true
	}
	if base.Import.Batch.UseCopy {
		dst.Import.Batch.UseCopy = true
	}
	if base.Import.Batch.ErrorPolicy != "" && base.Import.Batch.ErrorPolicy != "skip_row" {
		dst.Import.Batch.ErrorPolicy = base.Import.Batch.ErrorPolicy
	}
	// Preserve advanced Export knobs the scenario form does not model — the
	// form-built config used to silently drop them on every save. The builders
	// pre-fill the shipped defaults, so "untouched" means exactly those values.
	exportCSVUntouched := dst.Export.CSV.Delimiter == "," && dst.Export.CSV.Header &&
		dst.Export.CSV.NullRepresentation == "\\N" && dst.Export.CSV.LineTerminator == "" &&
		dst.Export.CSV.QuoteChar == "" && dst.Export.CSV.EscapeChar == "" &&
		dst.Export.CSV.Encoding == "" && len(dst.Export.CSV.NullOverrides) == 0 &&
		!dst.Export.CSV.EmptyStringToNull
	exportCSVCustom := !base.Export.CSV.IsZero() && (base.Export.CSV.Delimiter != "," ||
		!base.Export.CSV.Header || base.Export.CSV.NullRepresentation != "\\N" ||
		base.Export.CSV.LineTerminator != "" || base.Export.CSV.QuoteChar != "" ||
		base.Export.CSV.EscapeChar != "" || base.Export.CSV.Encoding != "" ||
		len(base.Export.CSV.NullOverrides) > 0 || base.Export.CSV.EmptyStringToNull)
	if exportCSVUntouched && exportCSVCustom {
		dst.Export.CSV = base.Export.CSV
	}
	if dst.Export.Batch.PageSize == 5000 && base.Export.Batch.PageSize > 0 && base.Export.Batch.PageSize != 5000 {
		dst.Export.Batch.PageSize = base.Export.Batch.PageSize
	}
	if dst.Export.Parallel == (config.ParallelConfig{Enabled: true, MaxWorkers: 4}) &&
		base.Export.Parallel != (config.ParallelConfig{Enabled: true, MaxWorkers: 4}) {
		dst.Export.Parallel = base.Export.Parallel
	}
	if dst.Export.Tables.Exclude.IsZero() && !base.Export.Tables.Exclude.IsZero() {
		dst.Export.Tables.Exclude = base.Export.Tables.Exclude
	}
	// Advanced Import knobs (the builder pre-fills the CSV null marker).
	importCSVUntouched := dst.Import.CSV.NullMarker == "\\N" && dst.Import.CSV.Delimiter == "" &&
		dst.Import.CSV.Encoding == "" && !dst.Import.CSV.HasHeader &&
		len(dst.Import.CSV.NullIdentifiers.Strings) == 0 && dst.Import.CSV.NullIdentifiers.Regex == "" &&
		!dst.Import.CSV.NullSemantics.OracleEmptyStringIsNull && !dst.Import.CSV.NullSemantics.NumericZeroNotNull
	importCSVCustom := base.Import.CSV.NullMarker != "\\N" || base.Import.CSV.Delimiter != "" ||
		base.Import.CSV.Encoding != "" || base.Import.CSV.HasHeader ||
		len(base.Import.CSV.NullIdentifiers.Strings) > 0 || base.Import.CSV.NullIdentifiers.Regex != "" ||
		base.Import.CSV.NullSemantics.OracleEmptyStringIsNull || base.Import.CSV.NullSemantics.NumericZeroNotNull
	if importCSVUntouched && importCSVCustom {
		dst.Import.CSV = base.Import.CSV
	}
	if !base.Import.DataTransforms.IsZero() && dst.Import.DataTransforms.IsZero() {
		dst.Import.DataTransforms = base.Import.DataTransforms
	}
	if base.Import.Batch.CommitInterval > 0 && dst.Import.Batch.CommitInterval == 0 {
		dst.Import.Batch.CommitInterval = base.Import.Batch.CommitInterval
	}
	if base.Import.Parallel != (config.ParallelConfig{}) && dst.Import.Parallel == (config.ParallelConfig{}) {
		dst.Import.Parallel = base.Import.Parallel
	}
	// Advanced DDL switches/mappings the form does not model.
	if base.DDL.SourceDialect != "" && dst.DDL.SourceDialect == "" {
		dst.DDL.SourceDialect = base.DDL.SourceDialect
	}
	if base.DDL.IncludeDrop && !dst.DDL.IncludeDrop {
		dst.DDL.IncludeDrop = true
	}
	if base.DDL.SplitByObject && !dst.DDL.SplitByObject {
		dst.DDL.SplitByObject = true
	}
	if base.DDL.IdentityToSerial && !dst.DDL.IdentityToSerial {
		dst.DDL.IdentityToSerial = true
	}
	if base.DDL.AddRowIDColumn && !dst.DDL.AddRowIDColumn {
		dst.DDL.AddRowIDColumn = true
	}
	if base.DDL.EmptyStringToNull && !dst.DDL.EmptyStringToNull {
		dst.DDL.EmptyStringToNull = true
	}
	if len(base.DDL.BooleanMapping) > 0 && len(dst.DDL.BooleanMapping) == 0 {
		dst.DDL.BooleanMapping = base.DDL.BooleanMapping
	}
}

func parseBoolDefault(v map[string]string, key string, def bool) bool {
	raw, ok := v[key]
	if !ok || strings.TrimSpace(raw) == "" {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "false", "0", "no", "off":
		return false
	case "true", "1", "yes", "on":
		return true
	default:
		return def
	}
}

func splitTables(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" || s == "*" {
		return []string{"*"}
	}
	var out []string
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// setMetadataSource fills the metadata section based on the metadata_type field.
func setMetadataSource(cfg *config.Config, v map[string]string) {
	switch v["metadata_type"] {
	case "csv":
		cfg.Metadata = config.MetadataConfig{Type: "csv", CSV: config.CSVConfig{
			Path: v["csv_path"], Delimiter: ",", HasHeader: true, ColumnNameMatching: "case_insensitive",
		}}
	case "xlsx":
		cfg.Metadata = config.MetadataConfig{Type: "xlsx", XLSX: config.XLSXConfig{Path: v["xlsx_path"]}}
	case "database":
		cfg.Metadata = config.MetadataConfig{Type: "database"}
		cfg.Source = config.DBConfig{
			Type:       v["source_type"],
			DSN:        v["source_dsn"],
			Schema:     v["source_schema"],
			Channel:    v["source_channel"],
			CompatMode: v["source_compat_mode"],
			Agent:      config.AgentConfig{JarsDir: v["agent_jars_dir"]},
		}
		if v["agent_jars_dir"] != "" {
			cfg.Agent.JarsDir = v["agent_jars_dir"]
		}
	}
}

func buildMigrateCfg(v map[string]string) *config.Config {
	srcSchema := v["source_schema"]
	tgtSchema := v["target_schema"]
	if tgtSchema == "" {
		tgtSchema = srcSchema
	}
	// Prefer an explicit schema_mapping; fall back to source→target.
	schemaMapping := parseSchemaMapping(v["schema_mapping"])
	if len(schemaMapping) == 0 && srcSchema != "" {
		schemaMapping = map[string]string{srcSchema: tgtSchema}
	}

	cfg := &config.Config{
		General: config.GeneralConfig{LogLevel: "info"},
		Agent:   config.AgentConfig{JarsDir: v["agent_jars_dir"]},
		Source:  config.DBConfig{Type: v["source_type"], DSN: v["source_dsn"], Schema: srcSchema, Channel: v["source_channel"], CompatMode: v["source_compat_mode"], Agent: config.AgentConfig{JarsDir: v["agent_jars_dir"]}},
		Target:  config.DBConfig{Type: v["target_type"], DSN: v["target_dsn"], Schema: tgtSchema, Channel: v["target_channel"], CompatMode: v["target_compat_mode"], Agent: config.AgentConfig{JarsDir: v["agent_jars_dir"]}},
		DDL: config.DDLConfig{
			TargetDialect:      v["target_type"],
			IncludeIfNotExists: true,
			SchemaMapping:      schemaMapping,
		},
		Export: config.ExportConfig{
			CSV:      config.ExportCSVConfig{Delimiter: ",", Header: true, NullRepresentation: "\\N"},
			Batch:    config.BatchConfig{Method: v["export_batch_method"], PageSize: 5000},
			Parallel: config.ParallelConfig{Enabled: true, MaxWorkers: 4},
			Tables:   config.TableListConfig{Include: splitTables(v["tables"])},
		},
		Import: config.ImportConfig{
			CSV:    config.ImportCSVConfig{NullMarker: "\\N"},
			Target: config.ImportTargetConfig{TruncateBefore: parseBoolDefault(v, "truncate_before", true)},
			Batch:  config.ImportBatchConfig{CommitInterval: 1000, ErrorPolicy: "skip_row"},
			// Web forms expose no FK toggle; without ordering, child tables
			// (e.g. EMP) import before parents (DEPT) and rows are silently
			// skipped. Correctness beats parallel here.
			Parallel: config.ParallelConfig{Enabled: true, MaxWorkers: 4, RespectForeignKeys: true},
			DataTransforms: config.DataTransforms{
				DatetimeFormat: "yyyyMMddHHmmss",
				TrimStrings:    true,
				NullIf:         []string{"NULL", "null", "\\N"},
			},
		},
	}
	setMetadataSource(cfg, v)
	return cfg
}

func buildDDLCfg(v map[string]string) *config.Config {
	cfg := &config.Config{
		General: config.GeneralConfig{LogLevel: "info"},
		DDL: config.DDLConfig{
			TargetDialect:      v["target_type"],
			IncludeComments:    true,
			IncludeIfNotExists: true,
		},
	}
	setMetadataSource(cfg, v)
	if m := parseSchemaMapping(v["schema_mapping"]); len(m) > 0 {
		cfg.DDL.SchemaMapping = m
	}
	cfg.Export.Tables.Include = splitTables(v["tables"])
	return cfg
}

// parseSchemaMapping parses "SRC:DST,SRC2:DST2" into a schema mapping.
func parseSchemaMapping(s string) map[string]string {
	m := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		kv := strings.SplitN(pair, ":", 2)
		if len(kv) == 2 {
			m[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
		}
	}
	return m
}

func formatSchemaMapping(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	pairs := make([]string, 0, len(m))
	for k, val := range m {
		pairs = append(pairs, k+":"+val)
	}
	sort.Strings(pairs)
	return strings.Join(pairs, ",")
}

// ExtractFormValues reverse-maps a Config into form field values so an uploaded
// config can populate a scenario form. It extracts every known field; the
// frontend applies only those present in the active scenario's form.
func ExtractFormValues(cfg *config.Config) map[string]string {
	v := map[string]string{}
	switch cfg.Metadata.Type {
	case "csv":
		v["metadata_type"] = "csv"
		v["csv_path"] = cfg.Metadata.CSV.Path
	case "xlsx":
		v["metadata_type"] = "xlsx"
		v["xlsx_path"] = cfg.Metadata.XLSX.Path
		v["data_output_dir"] = cfg.Metadata.XLSX.DataOutputDir
	case "database":
		v["metadata_type"] = "database"
	}
	v["source_type"] = cfg.Source.Type
	v["source_dsn"] = cfg.Source.DSN
	v["source_schema"] = cfg.Source.Schema
	v["source_channel"] = cfg.Source.Channel
	v["source_compat_mode"] = cfg.Source.CompatMode
	v["target_type"] = cfg.Target.Type
	if v["target_type"] == "" {
		v["target_type"] = cfg.DDL.TargetDialect
	}
	v["target_dsn"] = cfg.Target.DSN
	v["target_schema"] = cfg.Target.Schema
	v["target_channel"] = cfg.Target.Channel
	v["target_compat_mode"] = cfg.Target.CompatMode
	v["agent_jars_dir"] = cfg.Agent.JarsDir
	if cfg.Export.Format != "" {
		v["export_format"] = cfg.Export.Format
	}
	if cfg.Export.Batch.Method != "" {
		v["export_batch_method"] = cfg.Export.Batch.Method
	}
	if cfg.Import.Target.TruncateBefore {
		v["truncate_before"] = "true"
	} else if cfg.Import.Batch.CommitInterval > 0 || cfg.Import.SourceDir != "" || cfg.Target.Type != "" {
		v["truncate_before"] = "false"
	}
	if len(cfg.Export.Tables.Include) > 0 {
		v["tables"] = strings.Join(cfg.Export.Tables.Include, ",")
	} else {
		v["tables"] = "*"
	}
	v["schema_mapping"] = formatSchemaMapping(cfg.DDL.SchemaMapping)
	v["data_dir"] = cfg.Import.SourceDir
	return v
}

// DetectScenario guesses which scenario form best matches a config, so an
// upload can switch the form to the right scenario automatically.
func DetectScenario(cfg *config.Config) string {
	hasSource := cfg.Source.Type != ""
	hasTarget := cfg.Target.Type != ""
	// Data-export configs always set Export.OutputDir; the table-include list
	// alone does not (DDL/SELECT configs now also carry one).
	hasExport := cfg.Export.OutputDir != "" || cfg.Export.CSV.Delimiter != "" || cfg.Export.Batch.PageSize > 0
	hasImport := cfg.Import.SourceDir != "" || cfg.Import.CSV.NullMarker != "" || cfg.Import.Batch.CommitInterval > 0
	switch {
	case hasSource && hasTarget:
		return "migrate"
	case hasSource && hasExport:
		return "export"
	case hasTarget && hasImport:
		return "import"
	case cfg.Metadata.Type != "" && cfg.DDL.TargetDialect != "":
		return "export-ddl"
	default:
		return "migrate"
	}
}

func buildSelectCfg(v map[string]string) *config.Config {
	cfg := &config.Config{
		General: config.GeneralConfig{LogLevel: "info"},
		SelectGen: config.SelectGenConfig{
			OutputDir: "./output/select/",
			Batch:     config.BatchConfig{Method: "cursor", PageSize: 5000},
		},
	}
	setMetadataSource(cfg, v)
	cfg.DDL = config.DDLConfig{TargetDialect: v["target_type"]}
	cfg.Export.Tables.Include = splitTables(v["tables"])
	return cfg
}

func buildExportCfg(v map[string]string) *config.Config {
	format := strings.TrimSpace(v["export_format"])
	if format == "" {
		format = "csv"
	}
	return &config.Config{
		General:  config.GeneralConfig{LogLevel: "info"},
		Agent:    config.AgentConfig{JarsDir: v["agent_jars_dir"]},
		Metadata: config.MetadataConfig{Type: "database"},
		Source:   config.DBConfig{Type: v["source_type"], DSN: v["source_dsn"], Schema: v["source_schema"], Channel: v["source_channel"], CompatMode: v["source_compat_mode"], Agent: config.AgentConfig{JarsDir: v["agent_jars_dir"]}},
		Export: config.ExportConfig{
			OutputDir: "./output/data/",
			Format:    format,
			CSV: config.ExportCSVConfig{
				Delimiter:          ",",
				QuoteChar:          "\"",
				Header:             true,
				NullRepresentation: "\\N",
			},
			Batch:    config.BatchConfig{Method: v["export_batch_method"], PageSize: 5000},
			Parallel: config.ParallelConfig{Enabled: true, MaxWorkers: 4},
			Tables:   config.TableListConfig{Include: splitTables(v["tables"])},
		},
	}
}

func buildImportCfg(v map[string]string) *config.Config {
	tgtSchema := v["target_schema"]
	return &config.Config{
		General:  config.GeneralConfig{LogLevel: "info"},
		Agent:    config.AgentConfig{JarsDir: v["agent_jars_dir"]},
		Metadata: config.MetadataConfig{Type: "csv"},
		Target:   config.DBConfig{Type: v["target_type"], DSN: v["target_dsn"], Schema: tgtSchema, Channel: v["target_channel"], CompatMode: v["target_compat_mode"], Agent: config.AgentConfig{JarsDir: v["agent_jars_dir"]}},
		DDL: config.DDLConfig{
			TargetDialect:      v["target_type"],
			IncludeIfNotExists: true,
			SchemaMapping:      map[string]string{tgtSchema: tgtSchema},
		},
		Import: config.ImportConfig{
			SourceDir: v["data_dir"],
			Format:    "csv",
			CSV:       config.ImportCSVConfig{NullMarker: "\\N"},
			Target:    config.ImportTargetConfig{TruncateBefore: parseBoolDefault(v, "truncate_before", true)},
			Batch:     config.ImportBatchConfig{CommitInterval: 1000, ErrorPolicy: "skip_row"},
			Parallel:  config.ParallelConfig{Enabled: true, MaxWorkers: 4, RespectForeignKeys: true},
			DataTransforms: config.DataTransforms{
				DatetimeFormat: "yyyyMMddHHmmss",
				TrimStrings:    true,
				NullIf:         []string{"NULL", "null", "\\N"},
			},
		},
	}
}

func buildInsertCfg(v map[string]string) *config.Config {
	cfg := &config.Config{
		General: config.GeneralConfig{LogLevel: "info"},
		DDL:     config.DDLConfig{TargetDialect: v["target_type"]},
	}
	switch v["metadata_type"] {
	case "xlsx":
		out := v["data_output_dir"]
		if out == "" {
			out = "./output/data/"
		}
		cfg.Metadata = config.MetadataConfig{
			Type: "xlsx",
			XLSX: config.XLSXConfig{Path: v["xlsx_path"], DataOutputDir: out},
		}
	default:
		cfg.Metadata = config.MetadataConfig{Type: "csv"}
	}
	return cfg
}

func buildExportMetadataCfg(v map[string]string) *config.Config {
	return &config.Config{
		General:  config.GeneralConfig{LogLevel: "info"},
		Agent:    config.AgentConfig{JarsDir: v["agent_jars_dir"]},
		Metadata: config.MetadataConfig{Type: "database"},
		Source:   config.DBConfig{Type: v["source_type"], DSN: v["source_dsn"], Schema: v["source_schema"], Channel: v["source_channel"], CompatMode: v["source_compat_mode"], Agent: config.AgentConfig{JarsDir: v["agent_jars_dir"]}},
	}
}
