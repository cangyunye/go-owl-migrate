package diff

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cangyunye/go-owl-migrate/internal/dialect"
	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
)

// PlanOptions configure the preflight structure comparison.
type PlanOptions struct {
	// Keys overrides the compare key per left "SCHEMA.TABLE".
	Keys map[string][]string
	// IgnoreColumns lists column patterns excluded from comparison: a bare
	// column-name glob, or an exact "SCHEMA.TABLE.COLUMN".
	IgnoreColumns []string
	// SchemaMapping maps a left schema to the right schema holding its
	// counterpart (only needed when the right model spans several schemas).
	SchemaMapping map[string]string
	// Left and Right resolve each side's logical column types.
	Left, Right dialect.TypeMapper
}

// tableOnly drops the schema part of every include pattern, leaving the
// table names; nil when the patterns add up to "everything".
func tableOnly(include []string) []string {
	var out []string
	for _, item := range include {
		item = strings.TrimSpace(item)
		switch {
		case item == "" || item == "*":
			return nil
		}
		if _, table, ok := strings.Cut(item, "."); ok {
			item = table
		}
		if item == "" || item == "*" { // SCHEMA.* and "SCHEMA.": the whole schema
			return nil
		}
		out = append(out, item)
	}
	return out
}

// BuildPlan pairs the tables of two schemas and decides, per pair, the
// compare key and the compared columns. include selects the left tables with
// the table-selection glob semantics of the rest of the tool (empty selects
// everything). The two sides usually live in differently named schemas, so
// the right side takes the same table names whatever its schema is called —
// a "PROD.*" pattern must not empty the right side.
func BuildPlan(left, right *md.SchemaModel, include []string, opts PlanOptions) ([]TablePlan, error) {
	sel := md.SelectorFromInclude(include)
	rightSel := md.SelectorFromInclude(tableOnly(include))

	// Right tables by case-folded name; a mapped schema wins over the rest.
	rightIdx := make(map[string][]*md.TableDef, len(right.Tables))
	var rightSelected []*md.TableDef
	for _, t := range right.GetTables() {
		if !rightSel.Matches(t.TableSchema, t.TableName) {
			continue
		}
		rightSelected = append(rightSelected, t)
		k := strings.ToLower(t.TableName)
		rightIdx[k] = append(rightIdx[k], t)
	}
	rightOf := func(l *md.TableDef) *md.TableDef {
		cands := rightIdx[strings.ToLower(l.TableName)]
		if len(cands) == 0 {
			return nil
		}
		if want := opts.SchemaMapping[l.TableSchema]; want != "" {
			for _, c := range cands {
				if strings.EqualFold(c.TableSchema, want) {
					return c
				}
			}
		}
		if len(cands) > 1 {
			// Two right tables differing only in case: refuse to guess.
			return nil
		}
		return cands[0]
	}

	var plan []TablePlan
	paired := make(map[*md.TableDef]bool)
	for _, lt := range left.GetTables() {
		if !sel.Matches(lt.TableSchema, lt.TableName) {
			continue
		}
		rt := rightOf(lt)
		if rt == nil {
			plan = append(plan, TablePlan{
				TableKey: lt.TableSchema + "." + lt.TableName,
				Left:     lt,
				Status:   StatusOnlyLeft,
				Issues: []SchemaIssue{{
					Kind: IssueTableOnlyLeft, Severity: "warn",
					Message: "table exists on the left only",
				}},
				NoDataCompare: true,
			})
			continue
		}
		paired[rt] = true
		plan = append(plan, *analyzePair(lt, rt, opts))
	}
	for _, rt := range rightSelected {
		if paired[rt] {
			continue
		}
		plan = append(plan, TablePlan{
			TableKey: rt.TableSchema + "." + rt.TableName,
			Right:    rt,
			Status:   StatusOnlyRight,
			Issues: []SchemaIssue{{
				Kind: IssueTableOnlyRight, Severity: "warn",
				Message: "table exists on the right only",
			}},
			NoDataCompare: true,
		})
	}
	return plan, nil
}

// columnComparable reports whether a column can take part in a comparison.
// Hidden and virtual columns have no independent value to sync.
func columnComparable(c *md.ColumnDef) bool {
	return c.HiddenColumn != "YES" && strings.TrimSpace(c.VirtualExpression) == ""
}

func typeSig(c *md.ColumnDef) string {
	return fmt.Sprintf("%s(%d,%d,%d)", strings.ToUpper(strings.TrimSpace(c.DataType)), c.DataLength, c.DataPrecision, c.DataScale)
}

func isTextBase(b dialect.LogicalBase) bool {
	return b == dialect.LBVarchar || b == dialect.LBChar || b == dialect.LBCLOB
}

// ignoredBy reports whether a column matches an ignore pattern: a bare
// column-name glob ("updated_at", "*_ts") or a glob over the qualified
// "schema.table.column" ("*.updated_at", "app.orders.note").
func ignoredBy(patterns []string, schema, table, column string) bool {
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		target := strings.ToLower(column)
		if strings.Contains(p, ".") {
			target = strings.ToLower(schema + "." + table + "." + column)
		}
		if ok, _ := filepath.Match(strings.ToLower(p), target); ok {
			return true
		}
	}
	return false
}

// keyClass groups logical types whose values compare equal under the
// normalizer (INT 1 and DECIMAL 1.0 are the same key). Key columns must
// share a class; anything else cannot be matched reliably.
func keyClass(b dialect.LogicalBase) string {
	switch {
	case isExactNumeric(b):
		return "number"
	case isFloat(b):
		return "float"
	case b == dialect.LBVarchar || b == dialect.LBChar || b == dialect.LBCLOB || b == dialect.LBEnum || b == dialect.LBXML:
		return "text"
	case isBinary(b):
		return "binary"
	case b == dialect.LBTimestampTZ:
		return "instant"
	case isTime(b):
		return "time"
	case b == dialect.LBBoolean:
		return "bool"
	default:
		return b.String()
	}
}

// analyzePair compares the structure of one table pair and picks its key.
func analyzePair(l, r *md.TableDef, opts PlanOptions) *TablePlan {
	tp := &TablePlan{
		TableKey: l.TableSchema + "." + l.TableName,
		Left:     l,
		Right:    r,
	}
	lm, rm := opts.Left, opts.Right
	if lm == nil || rm == nil {
		tp.Issues = append(tp.Issues, SchemaIssue{Kind: IssueKeyUnknown, Severity: "error", Message: "no type mapper for one side"})
		tp.Status, tp.NoDataCompare = StatusKeyMismatch, true
		return tp
	}

	// ── columns ──
	lSeen := make(map[string]bool, len(l.Columns))
	for _, lc := range l.GetColumns() {
		if !columnComparable(lc) {
			continue
		}
		lSeen[strings.ToLower(lc.ColumnName)] = true
		rc := r.GetColumn(lc.ColumnName)
		if rc == nil || !columnComparable(rc) {
			tp.Issues = append(tp.Issues, SchemaIssue{
				Kind: IssueColumnOnlyLeft, Severity: "warn", Column: lc.ColumnName,
				Left: typeSig(lc), Message: "column exists on the left only; not compared",
			})
			continue
		}
		lt := lm.ToLogicalType(lc.DataType, lc.DataLength, lc.DataPrecision, lc.DataScale)
		rt := rm.ToLogicalType(rc.DataType, rc.DataLength, rc.DataPrecision, rc.DataScale)
		if typeSig(lc) != typeSig(rc) {
			sev := "info"
			if lt.Base != rt.Base {
				sev = "warn"
			}
			tp.Issues = append(tp.Issues, SchemaIssue{
				Kind: IssueColumnType, Severity: sev, Column: lc.ColumnName,
				Left: typeSig(lc), Right: typeSig(rc),
				Message: "column type differs; values are compared by the common logical type",
			})
		}
		if lc.Nullable != rc.Nullable {
			tp.Issues = append(tp.Issues, SchemaIssue{
				Kind: IssueColumnNullable, Severity: "info", Column: lc.ColumnName,
				Left: lc.Nullable, Right: rc.Nullable, Message: "nullability differs",
			})
		}
		if strings.TrimSpace(lc.DefaultValue) != strings.TrimSpace(rc.DefaultValue) {
			tp.Issues = append(tp.Issues, SchemaIssue{
				Kind: IssueColumnDefault, Severity: "info", Column: lc.ColumnName,
				Left: lc.DefaultValue, Right: rc.DefaultValue, Message: "default value differs",
			})
		}
		if isTextBase(lt.Base) || isTextBase(rt.Base) {
			if (lc.CharacterSet != "" && rc.CharacterSet != "" && !strings.EqualFold(lc.CharacterSet, rc.CharacterSet)) ||
				(lc.Collation != "" && rc.Collation != "" && !strings.EqualFold(lc.Collation, rc.Collation)) {
				tp.Issues = append(tp.Issues, SchemaIssue{
					Kind: IssueCharset, Severity: "info", Column: lc.ColumnName,
					Left:    strings.TrimSpace(lc.CharacterSet + " " + lc.Collation),
					Right:   strings.TrimSpace(rc.CharacterSet + " " + rc.Collation),
					Message: "character set / collation differs",
				})
			}
		}
		if ignoredBy(opts.IgnoreColumns, l.TableSchema, l.TableName, lc.ColumnName) {
			tp.Issues = append(tp.Issues, SchemaIssue{
				Kind: IssueIgnoredColumn, Severity: "info", Column: lc.ColumnName,
				Message: "column excluded from comparison",
			})
			continue
		}
		tp.Columns = append(tp.Columns, ColumnPair{Name: lc.ColumnName, Left: lc, Right: rc, Type: lt, Cross: lt.Base != rt.Base})
	}
	for _, rc := range r.GetColumns() {
		if columnComparable(rc) && !lSeen[strings.ToLower(rc.ColumnName)] {
			tp.Issues = append(tp.Issues, SchemaIssue{
				Kind: IssueColumnOnlyRight, Severity: "warn", Column: rc.ColumnName,
				Right: typeSig(rc), Message: "column exists on the right only; not compared",
			})
		}
	}

	// ── unique keys (informational unless they block the key choice) ──
	if !sameTupleSets(uniqueTuples(l), uniqueTuples(r)) {
		tp.Issues = append(tp.Issues, SchemaIssue{
			Kind: IssueIndexDifferent, Severity: "info",
			Message: "the set of primary/unique keys differs between the two tables",
		})
	}

	// ── compare key ──
	keyL, keyR, source, ok := chooseKey(l, r, opts.Keys[tp.TableKey], lm, rm, &tp.Issues)
	if ok {
		ok = checkKeyUsable(l, r, keyL, keyR, source, lm, rm, &tp.Issues)
	}
	if !ok {
		// chooseKey/checkKeyUsable always record the blocking reason.
		tp.Status, tp.NoDataCompare = StatusKeyMismatch, true
		for _, is := range tp.Issues {
			if is.Kind == IssueNoKey {
				tp.Status = StatusNoKey
			}
		}
		return tp
	}
	tp.KeyColumns, tp.KeyColumnsRight, tp.KeySource = keyL, keyR, source
	if source == "unique" {
		tp.Issues = append(tp.Issues, SchemaIssue{Kind: IssueUserKey, Severity: "info",
			Message: "no shared primary key; comparing by the unique index (" + strings.Join(keyL, ", ") + ")"})
	} else if source == "user" {
		tp.Issues = append(tp.Issues, SchemaIssue{Kind: IssueUserKey, Severity: "info",
			Message: "comparing by the configured key (" + strings.Join(keyL, ", ") + ")"})
	}
	return tp
}

// sameTupleSets compares two lists of column tuples as case-folded sets.
func sameTupleSets(a, b [][]string) bool {
	set := func(ts [][]string) map[string]bool {
		m := make(map[string]bool, len(ts))
		for _, t := range ts {
			low := make([]string, len(t))
			for i, c := range t {
				low[i] = strings.ToLower(c)
			}
			m[strings.Join(low, "\x00")] = true
		}
		return m
	}
	sa, sb := set(a), set(b)
	if len(sa) != len(sb) {
		return false
	}
	for k := range sa {
		if !sb[k] {
			return false
		}
	}
	return true
}

// pkColumns returns the primary-key column names in key order.
func pkColumns(t *md.TableDef) []string {
	pks := append([]*md.PrimaryKeyDef(nil), t.GetPrimaryKeys()...)
	if len(pks) == 0 {
		return nil
	}
	sort.Slice(pks, func(i, j int) bool { return pks[i].OrdinalPosition < pks[j].OrdinalPosition })
	out := make([]string, len(pks))
	for i, pk := range pks {
		out[i] = pk.ColumnName
	}
	return out
}

// uniqueTuples lists the unique column tuples of a table: the primary key
// first, then every plain (non-expression, non-partial) unique index.
func uniqueTuples(t *md.TableDef) [][]string {
	var out [][]string
	if pk := pkColumns(t); len(pk) > 0 {
		out = append(out, pk)
	}
	byName := make(map[string][]*md.IndexDef)
	var names []string
	for _, idx := range t.GetIndexes() {
		if !idx.IsUnique() {
			continue
		}
		if _, seen := byName[idx.IndexName]; !seen {
			names = append(names, idx.IndexName)
		}
		byName[idx.IndexName] = append(byName[idx.IndexName], idx)
	}
	sort.Strings(names)
	for _, name := range names {
		members := append([]*md.IndexDef(nil), byName[name]...)
		if strings.EqualFold(name, "PRIMARY") {
			continue // already covered by the primary key tuple
		}
		sort.Slice(members, func(i, j int) bool { return members[i].OrdinalPosition < members[j].OrdinalPosition })
		cols := make([]string, len(members))
		plain := true
		for i, m := range members {
			if strings.TrimSpace(m.ColumnName) == "" || strings.TrimSpace(m.Expression) != "" || strings.TrimSpace(m.WhereClause) != "" {
				plain = false
				break
			}
			cols[i] = m.ColumnName
		}
		if plain {
			out = append(out, cols)
		}
	}
	return out
}

// tupleAllNotNull reports whether every column of a tuple is NOT NULL.
func tupleAllNotNull(t *md.TableDef, cols []string) bool {
	for _, c := range cols {
		col := t.GetColumn(c)
		if col == nil || col.Nullable != "NO" {
			return false
		}
	}
	return true
}

// sameFold reports whether two column lists match case-insensitively, in order.
func sameFold(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}
	return true
}

// chooseKey picks the compare key: the configured key, else a shared primary
// key, else a shared all-NOT-NULL unique index. keyL/keyR carry each side's
// own column spelling.
func chooseKey(l, r *md.TableDef, user []string, lm, rm dialect.TypeMapper, issues *[]SchemaIssue) (keyL, keyR []string, source string, ok bool) {
	add := func(is SchemaIssue) { *issues = append(*issues, is) }

	if len(user) > 0 {
		keyL, keyR = make([]string, 0, len(user)), make([]string, 0, len(user))
		for _, name := range user {
			lc, rc := l.GetColumn(name), r.GetColumn(name)
			if lc == nil || rc == nil || !columnComparable(lc) || !columnComparable(rc) {
				add(SchemaIssue{Kind: IssueKeyUnknown, Severity: "error", Column: name,
					Message: fmt.Sprintf("configured compare-key column %q is missing on one side", name)})
				return nil, nil, "", false
			}
			keyL, keyR = append(keyL, lc.ColumnName), append(keyR, rc.ColumnName)
		}
		return keyL, keyR, "user", true
	}

	pkL, pkR := pkColumns(l), pkColumns(r)
	if len(pkL) > 0 && sameFold(pkL, pkR) {
		return pkL, pkR, "primary", true
	}
	if len(pkL) > 0 && len(pkR) > 0 {
		add(SchemaIssue{Kind: IssueKeyDifferent, Severity: "warn",
			Left: strings.Join(pkL, ", "), Right: strings.Join(pkR, ", "),
			Message: "the two primary keys differ; not usable as a shared compare key"})
	}

	// Shared unique index: fewest columns first, then lexical, for a stable choice.
	lUnique := uniqueTuples(l)
	sort.SliceStable(lUnique, func(i, j int) bool {
		if len(lUnique[i]) != len(lUnique[j]) {
			return len(lUnique[i]) < len(lUnique[j])
		}
		return strings.Join(lUnique[i], "\x00") < strings.Join(lUnique[j], "\x00")
	})
	for _, cand := range lUnique {
		if !tupleAllNotNull(l, cand) {
			continue
		}
		for _, rc := range uniqueTuples(r) {
			if sameFold(cand, rc) && tupleAllNotNull(r, rc) {
				keyL = append([]string(nil), cand...)
				keyR = make([]string, len(rc))
				for i, c := range rc {
					keyR[i] = r.GetColumn(c).ColumnName
				}
				return keyL, keyR, "unique", true
			}
		}
	}
	add(SchemaIssue{Kind: IssueNoKey, Severity: "error",
		Message: "no shared primary key or all-NOT-NULL unique index; rows cannot be identified (set diff.keys to choose one)"})
	return nil, nil, "", false
}

// checkKeyUsable rejects keys that cannot drive a keyset scan. A nullable
// key column never satisfies a range predicate, so such rows would be
// skipped silently; differing key types cannot be matched reliably; and
// differing collations order the key space differently on the two sides,
// so the range of a batch would not cover the same rows.
//
// A primary key is NOT NULL by definition, so its nullability is only
// reported (SQLite metadata, for one, shows NOT NULL solely when declared).
func checkKeyUsable(l, r *md.TableDef, keyL, keyR []string, source string, lm, rm dialect.TypeMapper, issues *[]SchemaIssue) bool {
	ok := true
	for i := range keyL {
		lc, rc := l.GetColumn(keyL[i]), r.GetColumn(keyR[i])
		if lc == nil || rc == nil {
			*issues = append(*issues, SchemaIssue{Kind: IssueKeyUnknown, Severity: "error", Column: keyL[i],
				Message: fmt.Sprintf("compare-key column %q is missing on one side", keyL[i])})
			return false
		}
		if lc.Nullable != "NO" || rc.Nullable != "NO" {
			is := SchemaIssue{Kind: IssueKeyNullable, Column: keyL[i]}
			if source == "primary" {
				is.Severity = "info"
				is.Message = fmt.Sprintf("primary key column %q is reported nullable by the metadata (SQLite declares NOT NULL only when written out); a row with NULL in it could not be compared", keyL[i])
			} else {
				is.Severity = "error"
				is.Message = fmt.Sprintf("compare-key column %q is nullable: NULL keys never match a key-range predicate and such rows would be skipped silently; use the primary key or an all-NOT-NULL unique index", keyL[i])
				ok = false
			}
			*issues = append(*issues, is)
		}
		lt := lm.ToLogicalType(lc.DataType, lc.DataLength, lc.DataPrecision, lc.DataScale)
		rt := rm.ToLogicalType(rc.DataType, rc.DataLength, rc.DataPrecision, rc.DataScale)
		if keyClass(lt.Base) != keyClass(rt.Base) {
			*issues = append(*issues, SchemaIssue{Kind: IssueKeyDifferent, Severity: "error", Column: keyL[i],
				Left: typeSig(lc), Right: typeSig(rc),
				Message: fmt.Sprintf("compare-key column %q has incompatible types on the two sides", keyL[i])})
			ok = false
		} else if keyClass(lt.Base) == "text" && lc.Collation != "" && rc.Collation != "" && !strings.EqualFold(lc.Collation, rc.Collation) {
			*issues = append(*issues, SchemaIssue{Kind: IssueCollation, Severity: "error", Column: keyL[i],
				Left: lc.Collation, Right: rc.Collation,
				Message: fmt.Sprintf("compare-key column %q uses different collations: the key range of a batch would not cover the same rows on both sides", keyL[i])})
			ok = false
		}
	}
	return ok
}
