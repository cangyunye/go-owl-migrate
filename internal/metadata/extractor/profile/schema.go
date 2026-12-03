package profile

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// Profile defines a declarative, observable metadata introspection scheme (and
// optional JDBC agent connection metadata) for one database dialect/product.
//
// Built-in profiles are embedded as YAML files; users can inspect/dump them,
// override individual queries via ~/.owl/migrate/profiles/<name>.yaml, or
// declare brand-new databases purely in YAML.
type Profile struct {
	Version     int                   `yaml:"version,omitempty" json:"version,omitempty"`
	Name        string                `yaml:"name" json:"name"`
	DisplayName string                `yaml:"display_name,omitempty" json:"display_name,omitempty"`
	Description string                `yaml:"description,omitempty" json:"description,omitempty"`
	Extends     string                `yaml:"extends,omitempty" json:"extends,omitempty"`
	Family      string                `yaml:"family,omitempty" json:"family,omitempty"`           // mysql | oracle | postgres
	Placeholder string                `yaml:"placeholder,omitempty" json:"placeholder,omitempty"` // "?" | ":N" | "$N"
	SchemaCase  string                `yaml:"schema_case,omitempty" json:"schema_case,omitempty"` // preserve | upper | lower
	JDBC        *JDBCSpec             `yaml:"jdbc,omitempty" json:"jdbc,omitempty"`
	Queries     map[string]*QuerySpec `yaml:"queries,omitempty" json:"queries,omitempty"`

	// Runtime-only provenance metadata (not serialized to YAML).
	Source      string `yaml:"-" json:"source,omitempty"`       // builtin | override | custom
	SourcePath  string `yaml:"-" json:"source_path,omitempty"`  // file path for override/custom
	RawYAML     string `yaml:"-" json:"raw_yaml,omitempty"`     // original YAML before inheritance merge
	BuiltinBase bool   `yaml:"-" json:"builtin_base,omitempty"` // true when an embedded builtin with this name exists
}

// JDBCSpec mirrors owljdbc.ProfileSpec so one YAML profile can register both
// JDBC agent connectivity and metadata queries for a new database type.
type JDBCSpec struct {
	DriverClass string   `yaml:"driver_class" json:"driver_class"`
	JarGlobs    []string `yaml:"jar_globs" json:"jar_globs"`
	URLTemplate string   `yaml:"url_template,omitempty" json:"url_template,omitempty"`
	DSNRaw      bool     `yaml:"dsn_raw,omitempty" json:"dsn_raw,omitempty"`
	DSNSyntax   string   `yaml:"dsn_syntax,omitempty" json:"dsn_syntax,omitempty"` // url | mysql-tcp | pg-kv | kv
}

// QuerySpec defines the SQL query, fallback SQLs, bind arguments, error policy,
// optional built-in enrichment hook, and result-column -> canonical IR mapping
// for a single metadata object type.
type QuerySpec struct {
	SQL         string              `yaml:"sql,omitempty" json:"sql,omitempty"`
	FallbackSQL []string            `yaml:"fallback_sql,omitempty" json:"fallback_sql,omitempty"`
	Binds       []string            `yaml:"binds,omitempty" json:"binds,omitempty"`         // schema | schema_upper | schema_lower | literal
	OnError     string              `yaml:"on_error,omitempty" json:"on_error,omitempty"`   // fail | warn_empty | skip
	Disabled    bool                `yaml:"disabled,omitempty" json:"disabled,omitempty"`   // explicitly disable an inherited object query
	Enrich      string              `yaml:"enrich,omitempty" json:"enrich,omitempty"`       // optional built-in post-processing hook
	Mapping     map[string]FieldMap `yaml:"mapping,omitempty" json:"mapping,omitempty"`     // IR field name -> SQL column / default / transform
	Description string              `yaml:"description,omitempty" json:"description,omitempty"`
}

// FieldMap maps one canonical IR struct field (e.g. TableDef.Engine or
// ColumnDef.Nullable) from a SQL result column, optional default value, and
// optional value normalizer transform.
//
// In YAML it supports both shorthand string form (`engine: engine`) and
// structured map form (`nullable: {col: nullable, transform: oracle_nullable, default: "YES"}`).
type FieldMap struct {
	Col       string `yaml:"col,omitempty" json:"col,omitempty"`
	Default   string `yaml:"default,omitempty" json:"default,omitempty"`
	Transform string `yaml:"transform,omitempty" json:"transform,omitempty"`
}

// UnmarshalYAML accepts either a plain column-name string or a structured map.
func (f *FieldMap) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var col string
		if err := value.Decode(&col); err != nil {
			return err
		}
		f.Col = strings.TrimSpace(col)
		f.Default = ""
		f.Transform = ""
		return nil
	case yaml.MappingNode:
		type rawFieldMap FieldMap
		var r rawFieldMap
		if err := value.Decode(&r); err != nil {
			return err
		}
		*f = FieldMap(r)
		f.Col = strings.TrimSpace(f.Col)
		f.Transform = strings.ToLower(strings.TrimSpace(f.Transform))
		return nil
	default:
		return fmt.Errorf("field mapping must be a column name string or {col, default, transform} map")
	}
}

// MarshalYAML emits compact shorthand string form when only Col is set.
func (f FieldMap) MarshalYAML() (any, error) {
	if f.Default == "" && f.Transform == "" && f.Col != "" {
		return f.Col, nil
	}
	type rawFieldMap FieldMap
	return rawFieldMap(f), nil
}

// Clone returns a deep copy of Profile so inheritance merging never mutates
// cached templates.
func (p *Profile) Clone() *Profile {
	if p == nil {
		return nil
	}
	cp := *p
	if p.JDBC != nil {
		j := *p.JDBC
		if len(p.JDBC.JarGlobs) > 0 {
			j.JarGlobs = append([]string(nil), p.JDBC.JarGlobs...)
		}
		cp.JDBC = &j
	}
	if p.Queries != nil {
		cp.Queries = make(map[string]*QuerySpec, len(p.Queries))
		for k, q := range p.Queries {
			cp.Queries[k] = q.Clone()
		}
	}
	return &cp
}

// Clone returns a deep copy of QuerySpec.
func (q *QuerySpec) Clone() *QuerySpec {
	if q == nil {
		return nil
	}
	cp := *q
	if len(q.FallbackSQL) > 0 {
		cp.FallbackSQL = append([]string(nil), q.FallbackSQL...)
	}
	if len(q.Binds) > 0 {
		cp.Binds = append([]string(nil), q.Binds...)
	}
	if q.Mapping != nil {
		cp.Mapping = make(map[string]FieldMap, len(q.Mapping))
		for k, v := range q.Mapping {
			cp.Mapping[k] = v
		}
	}
	return &cp
}

// EffectiveOnError returns the normalized error policy ("fail", "warn_empty",
// or "skip"), defaulting to "fail" for core objects and "warn_empty" for
// optional objects if not explicitly specified.
func (q *QuerySpec) EffectiveOnError(objectType string) string {
	if q == nil {
		return "skip"
	}
	switch strings.ToLower(strings.TrimSpace(q.OnError)) {
	case "fail", "warn_empty", "skip":
		return strings.ToLower(strings.TrimSpace(q.OnError))
	}
	switch objectType {
	case "tables", "columns", "primary_keys":
		return "fail"
	default:
		return "fail"
	}
}
