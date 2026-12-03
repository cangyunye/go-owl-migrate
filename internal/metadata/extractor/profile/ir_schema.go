package profile

import "strings"

// IRFieldDef describes one mappable field on a canonical metadata IR struct
// (internal/metadata/model.go). Used for both YAML validation and Web/CLI
// documentation cheat sheets.
type IRFieldDef struct {
	Name        string `json:"name"`
	Type        string `json:"type"` // string | int
	Required    bool   `json:"required,omitempty"`
	Description string `json:"description"`
	Example     string `json:"example,omitempty"`
}

// IRObjectSchema describes one queryable object category and all canonical IR
// struct fields that its query mapping can populate.
type IRObjectSchema struct {
	Object      string       `json:"object"`       // e.g. "tables", "views", "synonyms", "sequences"
	IRStruct    string       `json:"ir_struct"`    // e.g. "TableDef", "ViewDef", "SynonymDef", "SequenceDef"
	Label       string       `json:"label"`        // Chinese UI label
	Description string       `json:"description"`
	Core        bool         `json:"core"`         // required for data export
	Fields      []IRFieldDef `json:"fields"`
}

// SupportedTransforms lists the built-in value normalizers usable in FieldMap.Transform.
var SupportedTransforms = map[string]string{
	"":                "原样转换（自动 NULL 安全转字符串/整数）",
	"trim":            "去除首尾空白",
	"upper":           "转大写",
	"lower":           "转小写",
	"yes_no":          "规范化为 YES/NO（Y/YES/1/TRUE -> YES，其余 NO）",
	"oracle_nullable": "Oracle Y/N -> YES/NO（N -> NO，其余 YES）",
	"ob_yes_no":       "OceanBase 0/1 数值标志 -> YES/NO",
	"non_empty_yes":   "非空字符串 -> YES，空 -> NO",
	"seq_int":         "大整数/浮点序列值安全转 int（溢出 64 位归 0）",
}

// SupportedEnrichHooks lists built-in optional enrichment/post-processing hooks.
var SupportedEnrichHooks = map[string]string{
	"":                          "无额外后置处理（纯单 SQL 映射）",
	"mysql_partitions":          "MySQL 族：从 information_schema.partitions 补齐分区定义",
	"mysql_column_extra":        "MySQL 族：从 extra / column_type_raw 解析自增(auto_increment)、on update 与 ENUM",
	"oracle_partitions":         "Oracle 族：从 all_part_tables / all_part_key_columns / all_tab_partitions 补齐分区定义",
	"oracle_functions_ddl":      "Oracle 族：对函数/存储过程补抓 DBMS_METADATA.GET_DDL / all_source / all_arguments",
	"oracle_packages_ddl":       "Oracle 族：对包规范补抓 DBMS_METADATA.GET_DDL / all_source",
	"oracle_package_bodies_ddl": "Oracle 族：对包体补抓 DBMS_METADATA.GET_DDL / all_source",
	"oracle_mviews_ob_guard":    "OceanBase Oracle：查询 v$version，低于 4.3.3 自动跳过 all_mviews，缺失视图时降级空",
	"pg_tables_enrich":          "PostgreSQL 族：从 pg_class 补齐行数估算与分区键定义",
	"pg_identity_sequences":     "PostgreSQL 族：为 identity 列补齐绑定序列的 start/increment",
}

// ObjectOrder defines the canonical display and execution order for all 14
// queryable metadata categories.
var ObjectOrder = []string{
	"schemas",
	"tables",
	"columns",
	"primary_keys",
	"indexes",
	"foreign_keys",
	"views",
	"mviews",
	"sequences",
	"synonyms",
	"triggers",
	"functions",
	"packages",
	"package_bodies",
}

var irSchemas = []IRObjectSchema{
	{
		Object:      "schemas",
		IRStruct:    "string",
		Label:       "Schema / 库名列表",
		Description: "用于测试连接后回填可用 Schema 下拉列表",
		Fields: []IRFieldDef{
			{Name: "name", Type: "string", Required: true, Description: "Schema / 用户名 / 数据库名", Example: "schema_name"},
		},
	},
	{
		Object:      "tables",
		IRStruct:    "TableDef",
		Label:       "表 (Tables)",
		Description: "映射到 metadata.TableDef，数据导出与 DDL 生成的核心基础对象",
		Core:        true,
		Fields: []IRFieldDef{
			{Name: "table_schema", Type: "string", Description: "表所属 Schema（缺省自动填当前 schema）"},
			{Name: "table_name", Type: "string", Required: true, Description: "表名", Example: "table_name"},
			{Name: "table_type", Type: "string", Description: "对象类型（默认 TABLE）", Example: "TABLE"},
			{Name: "engine", Type: "string", Description: "存储引擎（MySQL/GoldenDB InnoDB 等）", Example: "engine"},
			{Name: "tablespace", Type: "string", Description: "表空间（Oracle 等）", Example: "tablespace_name"},
			{Name: "table_comment", Type: "string", Description: "表注释", Example: "table_comment"},
			{Name: "partitioned", Type: "string", Description: "是否分区表（YES/NO）", Example: "partitioned"},
			{Name: "partition_info", Type: "string", Description: "PARTITION BY 子句"},
			{Name: "row_format", Type: "string", Description: "行格式（MySQL/GoldenDB）", Example: "row_format"},
			{Name: "temporary", Type: "string", Description: "是否临时表（YES/NO）", Example: "temporary"},
			{Name: "row_count", Type: "int", Description: "估算行数", Example: "table_rows"},
			{Name: "charset", Type: "string", Description: "字符集"},
			{Name: "collation", Type: "string", Description: "排序规则", Example: "table_collation"},
			{Name: "owner", Type: "string", Description: "属主（缺省自动填当前 schema）"},
		},
	},
	{
		Object:      "columns",
		IRStruct:    "ColumnDef",
		Label:       "列 (Columns)",
		Description: "映射到 metadata.ColumnDef，描述表字段类型、精度、可空、默认值与自增属性",
		Core:        true,
		Fields: []IRFieldDef{
			{Name: "table_schema", Type: "string", Description: "表所属 Schema（缺省填当前 schema）"},
			{Name: "table_name", Type: "string", Required: true, Description: "表名", Example: "table_name"},
			{Name: "column_name", Type: "string", Required: true, Description: "列名", Example: "column_name"},
			{Name: "ordinal_position", Type: "int", Description: "列顺序（>=1；为 NULL 时自动按扫描顺序补齐）", Example: "ordinal_position"},
			{Name: "data_type", Type: "string", Required: true, Description: "源数据库原始数据类型名", Example: "data_type"},
			{Name: "data_length", Type: "int", Description: "字符/字节长度", Example: "char_length"},
			{Name: "data_precision", Type: "int", Description: "数值精度", Example: "num_precision"},
			{Name: "data_scale", Type: "int", Description: "数值小数位", Example: "num_scale"},
			{Name: "nullable", Type: "string", Description: "是否允许 NULL（YES/NO）", Example: "is_nullable"},
			{Name: "default_value", Type: "string", Description: "默认值表达式", Example: "column_default"},
			{Name: "column_comment", Type: "string", Description: "列注释", Example: "column_comment"},
			{Name: "is_identity", Type: "string", Description: "是否自增/标识列（YES/NO）", Example: "identity_column"},
			{Name: "identity_generation", Type: "string", Description: "自增模式（ALWAYS / BY DEFAULT）", Example: "identity_generation"},
			{Name: "identity_start", Type: "int", Description: "自增起始值", Example: "identity_start"},
			{Name: "identity_increment", Type: "int", Description: "自增步长", Example: "identity_increment"},
			{Name: "char_used", Type: "string", Description: "Oracle 字符语义（C/B）", Example: "char_used"},
			{Name: "hidden_column", Type: "string", Description: "是否隐藏列（YES/NO）"},
			{Name: "virtual_expression", Type: "string", Description: "虚拟列/生成列表达式"},
			{Name: "enum_values", Type: "string", Description: "枚举原始定义（如 enum('a','b')）"},
			{Name: "character_set", Type: "string", Description: "列字符集", Example: "charset"},
			{Name: "collation", Type: "string", Description: "列排序规则", Example: "collation"},
			{Name: "on_update", Type: "string", Description: "ON UPDATE 表达式（MySQL）"},
			{Name: "extra", Type: "string", Description: "附加属性列（供 mysql_column_extra 解析 auto_increment/on update）"},
			{Name: "column_type_raw", Type: "string", Description: "原始 column_type（供 mysql_column_extra 解析 ENUM）"},
		},
	},
	{
		Object:      "primary_keys",
		IRStruct:    "PrimaryKeyDef",
		Label:       "主键 (Primary Keys)",
		Description: "映射到 metadata.PrimaryKeyDef，用于游标分页导出与目标端建主键",
		Core:        true,
		Fields: []IRFieldDef{
			{Name: "table_schema", Type: "string", Description: "表所属 Schema（缺省填当前 schema）"},
			{Name: "table_name", Type: "string", Required: true, Description: "表名", Example: "table_name"},
			{Name: "constraint_name", Type: "string", Description: "主键约束名", Example: "constraint_name"},
			{Name: "column_name", Type: "string", Required: true, Description: "主键列名", Example: "column_name"},
			{Name: "ordinal_position", Type: "int", Description: "主键内列顺序", Example: "ordinal_position"},
		},
	},
	{
		Object:      "indexes",
		IRStruct:    "IndexDef",
		Label:       "索引 (Indexes)",
		Description: "映射到 metadata.IndexDef",
		Fields: []IRFieldDef{
			{Name: "table_schema", Type: "string", Description: "表所属 Schema（缺省填当前 schema）"},
			{Name: "table_name", Type: "string", Required: true, Description: "表名", Example: "table_name"},
			{Name: "index_name", Type: "string", Required: true, Description: "索引名", Example: "index_name"},
			{Name: "index_type", Type: "string", Description: "索引类型（BTREE/BITMAP/GIN/GIST/FULLTEXT/UNIQUE）", Example: "index_type"},
			{Name: "uniqueness", Type: "string", Description: "唯一性（UNIQUE/NONUNIQUE）", Example: "uniqueness"},
			{Name: "column_name", Type: "string", Description: "索引列名", Example: "column_name"},
			{Name: "ordinal_position", Type: "int", Description: "索引内列顺序", Example: "seq_in_index"},
			{Name: "expression", Type: "string", Description: "函数索引表达式", Example: "expression"},
			{Name: "descend", Type: "string", Description: "排序方向（ASC/DESC）"},
			{Name: "where_clause", Type: "string", Description: "部分索引过滤条件"},
		},
	},
	{
		Object:      "foreign_keys",
		IRStruct:    "ForeignKeyDef",
		Label:       "外键 (Foreign Keys)",
		Description: "映射到 metadata.ForeignKeyDef",
		Fields: []IRFieldDef{
			{Name: "constraint_name", Type: "string", Required: true, Description: "外键约束名", Example: "constraint_name"},
			{Name: "table_schema", Type: "string", Description: "表所属 Schema（缺省填当前 schema）"},
			{Name: "table_name", Type: "string", Required: true, Description: "子表表名", Example: "table_name"},
			{Name: "column_name", Type: "string", Required: true, Description: "子表列名", Example: "column_name"},
			{Name: "ref_schema", Type: "string", Description: "父表所属 Schema", Example: "ref_schema"},
			{Name: "ref_table", Type: "string", Required: true, Description: "父表表名", Example: "ref_table"},
			{Name: "ref_column", Type: "string", Required: true, Description: "父表列名", Example: "ref_column"},
			{Name: "delete_rule", Type: "string", Description: "ON DELETE 规则（CASCADE/SET NULL/NO ACTION 等）", Example: "delete_rule"},
			{Name: "update_rule", Type: "string", Description: "ON UPDATE 规则", Example: "update_rule"},
			{Name: "deferrable", Type: "string", Description: "延迟约束属性（DEFERRABLE/NOT DEFERRABLE）", Example: "deferrable"},
		},
	},
	{
		Object:      "views",
		IRStruct:    "ViewDef",
		Label:       "视图 (Views)",
		Description: "映射到 metadata.ViewDef",
		Fields: []IRFieldDef{
			{Name: "view_schema", Type: "string", Description: "视图所属 Schema（缺省填当前 schema）"},
			{Name: "view_name", Type: "string", Required: true, Description: "视图名", Example: "view_name"},
			{Name: "view_definition", Type: "string", Description: "视图 SELECT 定义", Example: "view_definition"},
			{Name: "view_comment", Type: "string", Description: "视图注释", Example: "view_comment"},
			{Name: "is_updatable", Type: "string", Description: "是否可更新（YES/NO）", Example: "is_updatable"},
			{Name: "check_option", Type: "string", Description: "CHECK OPTION", Example: "check_option"},
			{Name: "owner", Type: "string", Description: "属主", Example: "owner"},
		},
	},
	{
		Object:      "mviews",
		IRStruct:    "MViewDef",
		Label:       "物化视图 (Materialized Views)",
		Description: "映射到 metadata.MViewDef",
		Fields: []IRFieldDef{
			{Name: "mview_schema", Type: "string", Description: "物化视图所属 Schema（缺省填当前 schema）"},
			{Name: "mview_name", Type: "string", Required: true, Description: "物化视图名", Example: "mview_name"},
			{Name: "mview_query", Type: "string", Description: "物化视图查询语句", Example: "query"},
			{Name: "refresh_method", Type: "string", Description: "刷新方式（COMPLETE/FAST/FORCE）", Example: "refresh_method"},
			{Name: "refresh_mode", Type: "string", Description: "刷新模式（DEMAND/COMMIT）", Example: "refresh_mode"},
			{Name: "refresh_interval", Type: "string", Description: "刷新间隔"},
			{Name: "build_mode", Type: "string", Description: "构建模式（IMMEDIATE/DEFERRED）", Example: "build_mode"},
			{Name: "mview_comment", Type: "string", Description: "物化视图注释", Example: "comments"},
		},
	},
	{
		Object:      "sequences",
		IRStruct:    "SequenceDef",
		Label:       "序列 (Sequences)",
		Description: "映射到 metadata.SequenceDef",
		Fields: []IRFieldDef{
			{Name: "sequence_schema", Type: "string", Description: "序列所属 Schema（缺省填当前 schema）"},
			{Name: "sequence_name", Type: "string", Required: true, Description: "序列名", Example: "sequence_name"},
			{Name: "start_value", Type: "int", Description: "起始值（缺省自动从 current_value/min_value 推导）", Example: "start_value"},
			{Name: "increment_by", Type: "int", Description: "步长", Example: "increment_by"},
			{Name: "min_value", Type: "int", Description: "最小值", Example: "min_value"},
			{Name: "max_value", Type: "int", Description: "最大值（超大值记 0 表示无上限）", Example: "max_value"},
			{Name: "cycle", Type: "string", Description: "是否循环（YES/NO）", Example: "cycle_flag"},
			{Name: "cache_size", Type: "int", Description: "缓存大小", Example: "cache_size"},
			{Name: "order_flag", Type: "string", Description: "是否有序（YES/NO）", Example: "order_flag"},
			{Name: "current_value", Type: "int", Description: "当前值/最后分配值", Example: "last_number"},
			{Name: "data_type", Type: "string", Description: "序列数据类型（PG 等）", Example: "data_type"},
		},
	},
	{
		Object:      "synonyms",
		IRStruct:    "SynonymDef",
		Label:       "同义词 (Synonyms)",
		Description: "映射到 metadata.SynonymDef（Oracle/达梦/GoldenDB Oracle 等）",
		Fields: []IRFieldDef{
			{Name: "synonym_name", Type: "string", Required: true, Description: "同义词名", Example: "synonym_name"},
			{Name: "synonym_schema", Type: "string", Description: "同义词属主/Schema（PUBLIC 或用户名）", Example: "owner"},
			{Name: "target_schema", Type: "string", Description: "目标对象所属 Schema", Example: "table_owner"},
			{Name: "target_name", Type: "string", Required: true, Description: "目标对象名", Example: "table_name"},
			{Name: "is_public", Type: "string", Description: "是否公共同义词（YES/NO）", Example: "is_public"},
			{Name: "target_type", Type: "string", Description: "目标对象类型"},
		},
	},
	{
		Object:      "triggers",
		IRStruct:    "TriggerDef",
		Label:       "触发器 (Triggers)",
		Description: "映射到 metadata.TriggerDef",
		Fields: []IRFieldDef{
			{Name: "trigger_schema", Type: "string", Description: "触发器所属 Schema（缺省填当前 schema）"},
			{Name: "trigger_name", Type: "string", Required: true, Description: "触发器名", Example: "trigger_name"},
			{Name: "table_schema", Type: "string", Description: "目标表所属 Schema", Example: "table_owner"},
			{Name: "table_name", Type: "string", Required: true, Description: "目标表名", Example: "table_name"},
			{Name: "trigger_type", Type: "string", Description: "触发时机（BEFORE/AFTER/INSTEAD OF）", Example: "trigger_type"},
			{Name: "trigger_event", Type: "string", Description: "触发事件（INSERT/UPDATE/DELETE）", Example: "trigger_event"},
			{Name: "trigger_body", Type: "string", Description: "触发器主体代码", Example: "trigger_body"},
			{Name: "status", Type: "string", Description: "状态（ENABLED/DISABLED）", Example: "status"},
			{Name: "for_each", Type: "string", Description: "粒度（ROW/STATEMENT）", Example: "for_each"},
			{Name: "when_clause", Type: "string", Description: "WHEN 条件子句", Example: "when_clause"},
			{Name: "referencing", Type: "string", Description: "REFERENCING 子句"},
			{Name: "description", Type: "string", Description: "描述/头部定义", Example: "description"},
			{Name: "language", Type: "string", Description: "语言（SQL/PLSQL/PLPGSQL）", Example: "language"},
		},
	},
	{
		Object:      "functions",
		IRStruct:    "FunctionDef",
		Label:       "函数与存储过程 (Functions)",
		Description: "映射到 metadata.FunctionDef",
		Fields: []IRFieldDef{
			{Name: "function_schema", Type: "string", Description: "所属 Schema（缺省填当前 schema）"},
			{Name: "function_name", Type: "string", Required: true, Description: "函数/过程名", Example: "routine_name"},
			{Name: "function_type", Type: "string", Description: "类型（FUNCTION/PROCEDURE）", Example: "routine_type"},
			{Name: "return_type", Type: "string", Description: "返回值类型", Example: "return_type"},
			{Name: "function_body", Type: "string", Description: "主体定义", Example: "function_body"},
			{Name: "language", Type: "string", Description: "实现语言（SQL/PLSQL/PLPGSQL）", Example: "language"},
			{Name: "status", Type: "string", Description: "状态（ENABLED/VALID 等）", Example: "status"},
			{Name: "arguments", Type: "string", Description: "参数清单"},
			{Name: "auth_id", Type: "string", Description: "权限模式（DEFINER/CURRENT_USER）"},
			{Name: "deterministic", Type: "string", Description: "是否确定性（YES/NO）"},
			{Name: "parallel", Type: "string", Description: "并行标志"},
		},
	},
	{
		Object:      "packages",
		IRStruct:    "PackageDef",
		Label:       "包规范 (Packages)",
		Description: "映射到 metadata.PackageDef（Oracle 系）",
		Fields: []IRFieldDef{
			{Name: "package_schema", Type: "string", Description: "所属 Schema（缺省填当前 schema）"},
			{Name: "package_name", Type: "string", Required: true, Description: "包名", Example: "object_name"},
			{Name: "package_spec", Type: "string", Description: "包规范 DDL 源码"},
			{Name: "status", Type: "string", Description: "状态"},
			{Name: "auth_id", Type: "string", Description: "AUTHID"},
			{Name: "description", Type: "string", Description: "说明"},
		},
	},
	{
		Object:      "package_bodies",
		IRStruct:    "PackageBodyDef",
		Label:       "包体 (Package Bodies)",
		Description: "映射到 metadata.PackageBodyDef（Oracle 系）",
		Fields: []IRFieldDef{
			{Name: "package_schema", Type: "string", Description: "所属 Schema（缺省填当前 schema）"},
			{Name: "package_name", Type: "string", Required: true, Description: "包名", Example: "object_name"},
			{Name: "package_body", Type: "string", Description: "包体 DDL 源码"},
			{Name: "status", Type: "string", Description: "状态"},
		},
	},
}

var (
	irSchemaByObj  = map[string]IRObjectSchema{}
	irFieldsByObj  = map[string]map[string]IRFieldDef{}
	objectAliases  = map[string]string{"pk": "primary_keys", "fk": "foreign_keys"}
)

func init() {
	for _, s := range irSchemas {
		irSchemaByObj[s.Object] = s
		fm := make(map[string]IRFieldDef, len(s.Fields))
		for _, f := range s.Fields {
			fm[f.Name] = f
		}
		irFieldsByObj[s.Object] = fm
	}
}

// IRSchemas returns the full ordered list of canonical IR object schemas.
func IRSchemas() []IRObjectSchema {
	out := make([]IRObjectSchema, len(irSchemas))
	copy(out, irSchemas)
	return out
}

// CanonicalObjectName normalizes short aliases like "pk" -> "primary_keys" and
// "fk" -> "foreign_keys".
func CanonicalObjectName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if c, ok := objectAliases[n]; ok {
		return c
	}
	return n
}

// IsValidObject reports whether objectName is one of the 14 supported metadata
// object types (after alias normalization).
func IsValidObject(objectName string) bool {
	_, ok := irSchemaByObj[CanonicalObjectName(objectName)]
	return ok
}

// IsValidIRField reports whether fieldName is a recognized IR field for objectName.
func IsValidIRField(objectName, fieldName string) bool {
	fm, ok := irFieldsByObj[CanonicalObjectName(objectName)]
	if !ok {
		return false
	}
	_, exists := fm[strings.ToLower(strings.TrimSpace(fieldName))]
	return exists
}
