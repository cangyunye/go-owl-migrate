package extractor

import (
	"strings"

	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
)

// Capabilities 返回某源方言 querier 原生支持的对象类型集合（ADR-004：能力∩选择）。
// 优先直接从生效的 YAML MetadataProfile 推导（单一事实源，自动覆盖内置方言与用户
// 自定义 YAML profile）；SQLite3 / DuckDB 等非 YAML 嵌入式库保留固定能力集。
func Capabilities(dbType string) md.ObjectSet {
	if p, err := ResolveProfile(dbType); err == nil && p != nil {
		out := md.ObjectSet{}
		for obj, spec := range p.Queries {
			if obj == "schemas" || spec == nil || spec.Disabled || strings.TrimSpace(spec.SQL) == "" {
				continue
			}
			out[md.ObjectType(obj)] = true
		}
		if len(out) > 0 {
			return out
		}
	}

	base := normalizeDBType(dbType)
	out := md.ObjectSet{}
	add := func(names ...string) {
		for _, n := range names {
			out[md.ObjectType(n)] = true
		}
	}
	common := []string{"tables", "columns", "primary_keys", "indexes", "foreign_keys", "triggers", "views", "functions"}
	add(common...)
	switch base {
	case "oracle", "dameng":
		add("mviews", "sequences", "synonyms", "packages", "package_bodies")
	case "postgres":
		add("mviews", "sequences")
	}
	if strings.EqualFold(dbType, "oceanbase-mysql") {
		add("sequences")
	}
	return out
}
