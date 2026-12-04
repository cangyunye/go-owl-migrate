package profile

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Parse decodes a YAML metadata profile without resolving inheritance.
func Parse(data []byte) (*Profile, error) {
	var p Profile
	if err := yaml.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("parse metadata profile yaml: %w", err)
	}
	p.Name = strings.ToLower(strings.TrimSpace(p.Name))
	p.Extends = strings.ToLower(strings.TrimSpace(p.Extends))
	p.Family = strings.ToLower(strings.TrimSpace(p.Family))
	p.Placeholder = strings.TrimSpace(p.Placeholder)
	p.SchemaCase = strings.ToLower(strings.TrimSpace(p.SchemaCase))
	p.RawYAML = string(data)

	// Normalize query keys (e.g., pk -> primary_keys, fk -> foreign_keys) and
	// mapping keys (lowercase).
	if len(p.Queries) > 0 {
		norm := make(map[string]*QuerySpec, len(p.Queries))
		for k, q := range p.Queries {
			ck := CanonicalObjectName(k)
			if q == nil {
				continue
			}
			if len(q.Mapping) > 0 {
				nm := make(map[string]FieldMap, len(q.Mapping))
				for mk, mv := range q.Mapping {
					nm[strings.ToLower(strings.TrimSpace(mk))] = mv
				}
				q.Mapping = nm
			}
			norm[ck] = q
		}
		p.Queries = norm
	}
	return &p, nil
}

// Merge overlays child onto a clone of parent.
// Scalar fields in child override parent when non-empty. Queries merge per
// object key: if child marks an object Disabled=true, that query is cleared;
// otherwise non-empty SQL/FallbackSQL/Binds/OnError/Enrich/Mapping fields in
// child override parent while preserving unspecified fields.
func Merge(parent, child *Profile) *Profile {
	if parent == nil {
		return child.Clone()
	}
	if child == nil {
		return parent.Clone()
	}
	out := parent.Clone()
	if child.Version > 0 {
		out.Version = child.Version
	}
	if child.Name != "" {
		out.Name = child.Name
	}
	if child.DisplayName != "" {
		out.DisplayName = child.DisplayName
	}
	if child.Description != "" {
		out.Description = child.Description
	}
	out.Extends = child.Extends
	if child.Family != "" {
		out.Family = child.Family
	}
	if child.Placeholder != "" {
		out.Placeholder = child.Placeholder
	}
	if child.SchemaCase != "" {
		out.SchemaCase = child.SchemaCase
	}
	if child.JDBC != nil {
		j := *child.JDBC
		if len(child.JDBC.JarGlobs) > 0 {
			j.JarGlobs = append([]string(nil), child.JDBC.JarGlobs...)
		}
		out.JDBC = &j
	}
	if out.Queries == nil {
		out.Queries = make(map[string]*QuerySpec)
	}
	for obj, cq := range child.Queries {
		if cq == nil {
			continue
		}
		if cq.Disabled {
			delete(out.Queries, obj)
			continue
		}
		pq, exists := out.Queries[obj]
		if !exists || pq == nil {
			out.Queries[obj] = cq.Clone()
			continue
		}
		merged := pq.Clone()
		if strings.TrimSpace(cq.SQL) != "" {
			merged.SQL = cq.SQL
			// If child replaces primary SQL without specifying fallback_sql,
			// drop parent's fallback_sql unless explicitly provided so stale
			// parent fallbacks don't run unexpectedly against custom SQL.
			if cq.FallbackSQL == nil {
				merged.FallbackSQL = nil
			}
		}
		if cq.FallbackSQL != nil {
			merged.FallbackSQL = append([]string(nil), cq.FallbackSQL...)
		}
		if cq.Binds != nil {
			merged.Binds = append([]string(nil), cq.Binds...)
		}
		if cq.OnError != "" {
			merged.OnError = cq.OnError
		}
		if cq.Enrich != "" {
			if cq.Enrich == "none" || cq.Enrich == "-" {
				merged.Enrich = ""
			} else {
				merged.Enrich = cq.Enrich
			}
		}
		if cq.Description != "" {
			merged.Description = cq.Description
		}
		if len(cq.Mapping) > 0 {
			if merged.Mapping == nil {
				merged.Mapping = make(map[string]FieldMap, len(cq.Mapping))
			}
			for fk, fv := range cq.Mapping {
				merged.Mapping[fk] = fv
			}
		}
		out.Queries[obj] = merged
	}
	out.Source = child.Source
	out.SourcePath = child.SourcePath
	out.RawYAML = child.RawYAML
	out.BuiltinBase = child.BuiltinBase
	return out
}

// Resolve resolves a profile's extends chain using lookup, detecting cycles and
// applying placeholder normalization if the final profile specifies a different
// placeholder style than its inherited queries.
func Resolve(name string, lookup func(string) (*Profile, bool)) (*Profile, error) {
	return resolveRec(strings.ToLower(strings.TrimSpace(name)), lookup, map[string]bool{})
}

func resolveRec(name string, lookup func(string) (*Profile, bool), visiting map[string]bool) (*Profile, error) {
	if visiting[name] {
		return nil, fmt.Errorf("cyclic metadata profile inheritance involving %q", name)
	}
	raw, ok := lookup(name)
	if !ok || raw == nil {
		return nil, fmt.Errorf("metadata profile %q not found", name)
	}
	visiting[name] = true
	defer delete(visiting, name)

	var resolved *Profile
	if raw.Extends != "" {
		parent, err := resolveRec(raw.Extends, lookup, visiting)
		if err != nil {
			return nil, fmt.Errorf("profile %q extends %q: %w", name, raw.Extends, err)
		}
		resolved = Merge(parent, raw)
	} else {
		resolved = raw.Clone()
	}

	if resolved.Placeholder == "" {
		switch resolved.Family {
		case "oracle":
			resolved.Placeholder = ":N"
		case "postgres":
			resolved.Placeholder = "$N"
		default:
			resolved.Placeholder = "?"
		}
	}
	if resolved.SchemaCase == "" {
		resolved.SchemaCase = "preserve"
	}

	// Ensure all query SQLs conform to the profile's declared placeholder style.
	if resolved.Placeholder != "" {
		for _, q := range resolved.Queries {
			if q == nil {
				continue
			}
			if q.SQL != "" {
				q.SQL = RewritePlaceholders(q.SQL, resolved.Placeholder)
			}
			for i, fsql := range q.FallbackSQL {
				q.FallbackSQL[i] = RewritePlaceholders(fsql, resolved.Placeholder)
			}
		}
	}
	return resolved, nil
}

var (
	reOracleBind = regexp.MustCompile(`:\d+`)
	rePGBind     = regexp.MustCompile(`\$\d+`)
)

// RewritePlaceholders rewrites bind placeholders inside SQL outside single-quoted
// string literals into targetStyle ("?", ":N", or "$N").
//
// Numbered styles keep their original numbers (:3 → $3), and SQL that is
// already in the target numbered style is returned verbatim — renumbering
// would silently break deliberately reused placeholders such as
// `WHERE a = $1 OR b = $1` (two placeholders collapse into one binding slot)
// and desync the declared binds. Only SQL involving the anonymous "?" style
// gets sequentially renumbered.
func RewritePlaceholders(sqlText, targetStyle string) string {
	switch targetStyle {
	case "?", ":N", "$N":
	default:
		return sqlText
	}
	if targetStyle != "?" {
		// Already conforming numbered SQL: pass through untouched. Scan only
		// the quoted-stripped text so a literal like 'v:$1' doesn't mask a
		// needed rewrite.
		re := reOracleBind
		if targetStyle == "$N" {
			re = rePGBind
		}
		if re.MatchString(stripSQLStringLiterals(sqlText)) {
			return sqlText
		}
	}
	var out strings.Builder
	out.Grow(len(sqlText))
	seq := 0
	nextToken := func() string {
		seq++
		switch targetStyle {
		case ":N":
			return fmt.Sprintf(":%d", seq)
		case "$N":
			return fmt.Sprintf("$%d", seq)
		default:
			return "?"
		}
	}

	inSingle := false
	for i := 0; i < len(sqlText); {
		ch := sqlText[i]
		if ch == '\'' {
			out.WriteByte(ch)
			i++
			if inSingle && i < len(sqlText) && sqlText[i] == '\'' {
				out.WriteByte('\'')
				i++
				continue
			}
			inSingle = !inSingle
			continue
		}
		if inSingle {
			out.WriteByte(ch)
			i++
			continue
		}
		if ch == '?' {
			out.WriteString(nextToken())
			i++
			continue
		}
		if (ch == ':' || ch == '$') && i+1 < len(sqlText) && sqlText[i+1] >= '0' && sqlText[i+1] <= '9' {
			// Don't touch PG cast operator `::`
			if ch == ':' && i > 0 && sqlText[i-1] == ':' {
				out.WriteByte(ch)
				i++
				continue
			}
			j := i + 1
			num := 0
			for j < len(sqlText) && sqlText[j] >= '0' && sqlText[j] <= '9' {
				num = num*10 + int(sqlText[j]-'0')
				j++
			}
			if targetStyle == "?" {
				out.WriteString(nextToken())
			} else {
				// Numbered → numbered: keep the original number so reused
				// placeholders stay reused (:1 … :1 → $1 … $1).
				prefix := ":"
				if targetStyle == "$N" {
					prefix = "$"
				}
				out.WriteString(prefix + strconv.Itoa(num))
			}
			i = j
			continue
		}
		out.WriteByte(ch)
		i++
	}
	return out.String()
}

// Validate checks a resolved (or standalone) profile for schema, JDBC, and IR
// mapping correctness. Returns all discovered issues combined into one error.
func Validate(p *Profile) error {
	if p == nil {
		return fmt.Errorf("metadata profile is nil")
	}
	var errs []string
	if p.Name == "" {
		errs = append(errs, "name is required")
	}
	if p.Family != "" && p.Family != "mysql" && p.Family != "oracle" && p.Family != "postgres" {
		errs = append(errs, fmt.Sprintf("invalid family %q (want mysql, oracle, or postgres)", p.Family))
	}
	if p.Extends == "" && p.Family == "" {
		errs = append(errs, "family is required when extends is empty")
	}
	if p.Placeholder != "" && p.Placeholder != "?" && p.Placeholder != ":N" && p.Placeholder != "$N" {
		errs = append(errs, fmt.Sprintf("invalid placeholder %q (want ?, :N, or $N)", p.Placeholder))
	}
	if p.SchemaCase != "" && p.SchemaCase != "preserve" && p.SchemaCase != "upper" && p.SchemaCase != "lower" {
		errs = append(errs, fmt.Sprintf("invalid schema_case %q (want preserve, upper, or lower)", p.SchemaCase))
	}

	if p.JDBC != nil {
		if strings.TrimSpace(p.JDBC.DriverClass) == "" {
			errs = append(errs, "jdbc.driver_class is required when jdbc section is present")
		}
		if len(p.JDBC.JarGlobs) == 0 {
			errs = append(errs, "jdbc.jar_globs must have at least one glob pattern")
		}
		if !p.JDBC.DSNRaw && strings.TrimSpace(p.JDBC.URLTemplate) == "" {
			errs = append(errs, "jdbc.url_template is required unless jdbc.dsn_raw is true")
		}
		if p.JDBC.DSNSyntax != "" {
			switch p.JDBC.DSNSyntax {
			case "url", "mysql-tcp", "pg-kv", "kv":
			default:
				errs = append(errs, fmt.Sprintf("invalid jdbc.dsn_syntax %q (want url, mysql-tcp, pg-kv, or kv)", p.JDBC.DSNSyntax))
			}
		}
	}

	keys := make([]string, 0, len(p.Queries))
	for k := range p.Queries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, obj := range keys {
		q := p.Queries[obj]
		if !IsValidObject(obj) {
			errs = append(errs, fmt.Sprintf("unknown query object %q", obj))
			continue
		}
		if q == nil || q.Disabled {
			continue
		}
		if q.OnError != "" && q.OnError != "fail" && q.OnError != "warn_empty" && q.OnError != "skip" {
			errs = append(errs, fmt.Sprintf("queries.%s: invalid on_error %q (want fail, warn_empty, or skip)", obj, q.OnError))
		}
		if q.Enrich != "" && q.Enrich != "none" && q.Enrich != "-" {
			if _, ok := SupportedEnrichHooks[q.Enrich]; !ok {
				errs = append(errs, fmt.Sprintf("queries.%s: unknown enrich hook %q", obj, q.Enrich))
			}
		}
		for field, fm := range q.Mapping {
			if !IsValidIRField(obj, field) {
				errs = append(errs, fmt.Sprintf("queries.%s.mapping: unknown IR field %q", obj, field))
			}
			if fm.Transform != "" {
				if _, ok := SupportedTransforms[fm.Transform]; !ok {
					errs = append(errs, fmt.Sprintf("queries.%s.mapping.%s: unknown transform %q", obj, field, fm.Transform))
				}
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("invalid metadata profile %q:\n  - %s", p.Name, strings.Join(errs, "\n  - "))
	}
	return nil
}

// RenderYAML marshals a resolved Profile cleanly into YAML for CLI dump and Web
// observation, keeping queries ordered canonically.
func RenderYAML(p *Profile) (string, error) {
	if p == nil {
		return "", fmt.Errorf("nil profile")
	}
	// Use yaml.Node so queries render in canonical ObjectOrder rather than
	// random alphabetical map order.
	cp := p.Clone()
	if cp.Version == 0 {
		cp.Version = 1
	}
	raw, err := yaml.Marshal(cp)
	if err != nil {
		return "", err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return string(raw), nil
	}
	if len(doc.Content) > 0 && doc.Content[0].Kind == yaml.MappingNode {
		root := doc.Content[0]
		for i := 0; i+1 < len(root.Content); i += 2 {
			if root.Content[i].Value == "queries" && root.Content[i+1].Kind == yaml.MappingNode {
				reorderMappingNode(root.Content[i+1], ObjectOrder)
				break
			}
		}
	}
	var sb strings.Builder
	enc := yaml.NewEncoder(&sb)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return string(raw), nil
	}
	_ = enc.Close()
	return sb.String(), nil
}

func reorderMappingNode(m *yaml.Node, order []string) {
	rank := make(map[string]int, len(order))
	for i, k := range order {
		rank[k] = i
	}
	type pair struct{ k, v *yaml.Node }
	pairs := make([]pair, 0, len(m.Content)/2)
	for i := 0; i+1 < len(m.Content); i += 2 {
		pairs = append(pairs, pair{m.Content[i], m.Content[i+1]})
	}
	sort.SliceStable(pairs, func(i, j int) bool {
		ri, okI := rank[pairs[i].k.Value]
		rj, okJ := rank[pairs[j].k.Value]
		if okI && okJ {
			return ri < rj
		}
		if okI {
			return true
		}
		if okJ {
			return false
		}
		return pairs[i].k.Value < pairs[j].k.Value
	})
	m.Content = m.Content[:0]
	for _, p := range pairs {
		m.Content = append(m.Content, p.k, p.v)
	}
}

// stripSQLStringLiterals removes single-quoted string literal contents (a
// doubled quote inside a literal is kept as one placeholder char) so pattern
// scans for placeholders don't misread literal text like '12:00:00'.
func stripSQLStringLiterals(sqlText string) string {
	var out strings.Builder
	out.Grow(len(sqlText))
	inSingle := false
	for i := 0; i < len(sqlText); i++ {
		ch := sqlText[i]
		if ch == '\'' {
			if inSingle && i+1 < len(sqlText) && sqlText[i+1] == '\'' {
				i++
				continue
			}
			inSingle = !inSingle
			out.WriteByte(ch)
			continue
		}
		if !inSingle {
			out.WriteByte(ch)
		}
	}
	return out.String()
}

// PlaceholderCount estimates the number of bind placeholders in a SQL string
// (used for validating binds length). String literals are skipped (so
// '12:00:00' contributes nothing). For numbered styles (:N / $N) the count is
// the highest number seen — bindings are addressed by number, so a reused
// `WHERE a = $1 OR b = $1` needs one parameter, not two.
func PlaceholderCount(sqlText string) int {
	qCount := 0
	maxNum := 0
	inSingle := false
	for i := 0; i < len(sqlText); i++ {
		ch := sqlText[i]
		if ch == '\'' {
			if inSingle && i+1 < len(sqlText) && sqlText[i+1] == '\'' {
				i++
				continue
			}
			inSingle = !inSingle
			continue
		}
		if inSingle {
			continue
		}
		if ch == '?' {
			qCount++
			continue
		}
		if (ch == ':' || ch == '$') && i+1 < len(sqlText) && sqlText[i+1] >= '0' && sqlText[i+1] <= '9' {
			if ch == ':' && i > 0 && sqlText[i-1] == ':' {
				continue // PG cast `::`, not a bind
			}
			j := i + 1
			num := 0
			for j < len(sqlText) && sqlText[j] >= '0' && sqlText[j] <= '9' {
				num = num*10 + int(sqlText[j]-'0')
				j++
			}
			if num > maxNum {
				maxNum = num
			}
			i = j - 1
		}
	}
	if qCount > 0 {
		return qCount
	}
	return maxNum
}
