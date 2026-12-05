package diff

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cangyunye/go-owl-migrate/internal/dbconn"
	"github.com/cangyunye/go-owl-migrate/internal/dialect"
	"github.com/cangyunye/go-owl-migrate/internal/dsnfields"
	"github.com/cangyunye/go-owl-migrate/internal/registry"
)

// Bind placeholder styles.
const (
	PlaceholderQmark  = "qmark"  // ?
	PlaceholderDollar = "dollar" // $1
	PlaceholderColon  = "colon"  // :1
)

// Endpoint is one side of a comparison: a live connection plus the dialect
// facts the SQL builder needs.
type Endpoint struct {
	Side   Side
	Type   string // config type, e.g. mysql / postgres / dm
	Family string // wire family, see dbconn.Family
	Schema string // configured schema (labels and qualified names)
	DB     *sql.DB
	Mapper dialect.TypeMapper
	Quoter dialect.IdentifierQuoter
	// Placeholder is one of PlaceholderQmark/Dollar/Colon.
	Placeholder string
	// ExpandedKey renders composite key ranges in the lexicographic
	// "k1 >= ? AND (k1 > ? OR k2 > ?)" form instead of "(k1, k2) > (?, ?)".
	// Oracle has no row-value bind comparison and distributed proxies often
	// reject it, so both get the expanded form.
	ExpandedKey bool

	oracleOnce   sync.Once
	oracleLegacy bool
}

// ResolveDialect returns the dialect for a database type, falling back to the
// base dialect of its wire family for aliases and agent-profile types.
func ResolveDialect(dbType string) (dialect.Dialect, error) {
	if d, err := registry.Get(dbType); err == nil {
		return d, nil
	}
	family := dbconn.Family(dbType)
	if d, err := registry.Get(family); err == nil {
		return d, nil
	}
	return dialect.Dialect{}, fmt.Errorf("no dialect for database type %q (family %q)", dbType, family)
}

// NewEndpoint builds the left or right endpoint for an open connection.
func NewEndpoint(side Side, dbType, schema string, db *sql.DB, placeholder string) (*Endpoint, error) {
	d, err := ResolveDialect(dbType)
	if err != nil {
		return nil, err
	}
	return newEndpoint(side, dbType, dbconn.Family(dbType), schema, db, d, placeholder), nil
}

// newEndpoint is the dialect-injecting constructor (tests pass a stub).
func newEndpoint(side Side, dbType, family, schema string, db *sql.DB, d dialect.Dialect, placeholder string) *Endpoint {
	if placeholder == "" {
		switch family {
		case "mysql", "sqlite3", "duckdb":
			placeholder = PlaceholderQmark
		case "oracle":
			placeholder = PlaceholderColon
		default:
			placeholder = PlaceholderDollar
		}
	}
	return &Endpoint{
		Side:        side,
		Type:        dbType,
		Family:      family,
		Schema:      schema,
		DB:          db,
		Mapper:      d.TypeMapper,
		Quoter:      d.IdentifierQuoter,
		Placeholder: placeholder,
		ExpandedKey: family == "oracle",
	}
}

// ValidatePair reports whether two configured databases can be compared:
// both are named, and they belong to the same wire family — values are
// matched as one database would match them, which across dialects they are
// not.
func ValidatePair(leftType, leftDSN, rightType, rightDSN string) error {
	if strings.TrimSpace(leftType) == "" || strings.TrimSpace(leftDSN) == "" ||
		strings.TrimSpace(rightType) == "" || strings.TrimSpace(rightDSN) == "" {
		return errors.New("the left and the right database are both needed (type and dsn)")
	}
	if lf, rf := dbconn.Family(leftType), dbconn.Family(rightType); lf != rf {
		return fmt.Errorf("the left (%s, %s family) and the right (%s, %s family) database belong to different families; cross-dialect data comparison is not supported",
			leftType, lf, rightType, rf)
	}
	return nil
}

// SchemaOf is the schema a side is read schema by schema: the configured
// one, or — for MySQL, where the DSN already names it — the database. A
// network database with neither is an error naming the side; an embedded one
// needs none.
func SchemaOf(side, dbType, dsn, schema string) (string, error) {
	if schema = strings.TrimSpace(schema); schema != "" {
		return schema, nil
	}
	if dbconn.Family(dbType) == "mysql" {
		if f, err := dsnfields.Decompose(dbType, dsn); err == nil && f.Database != "" {
			return f.Database, nil
		}
	}
	switch strings.ToLower(strings.TrimSpace(dbType)) {
	case "sqlite3", "duckdb":
		return "", nil
	}
	return "", fmt.Errorf("diff needs the schema of the %s database: set %s.schema", side, side)
}

// Info returns the password-free identity used in reports.
func (e *Endpoint) Info(label string) EndpointInfo {
	return EndpointInfo{Label: label, Type: e.Type, Schema: e.Schema, Family: e.Family}
}

func (e *Endpoint) quote(name string) string {
	if e.Quoter != nil {
		return e.Quoter.QuotePreserve(name)
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// qualifiedName renders the schema-qualified table name for data queries.
// Embedded SQLite has no schema segment; Oracle resolves the owner in upper
// case (same rule as the exporter's runtime queries).
func (e *Endpoint) qualifiedName(schema, table string) string {
	t := e.quote(table)
	if e.Family == "sqlite3" || strings.TrimSpace(schema) == "" {
		return t
	}
	s := schema
	if e.Family == "oracle" {
		s = strings.ToUpper(s)
	}
	return e.quote(s) + "." + t
}

// OracleLegacy reports whether the server lacks OFFSET/FETCH support (11g),
// probed once per endpoint.
func (e *Endpoint) OracleLegacy(ctx context.Context) bool {
	e.oracleOnce.Do(func() {
		if e.Family == "oracle" {
			e.oracleLegacy = !dbconn.OracleSupportsRowLimiting(ctx, e.DB)
		}
	})
	return e.oracleLegacy
}

// tableRef holds the rendered SQL fragments of one table on one endpoint.
type tableRef struct {
	from       string
	selectList string
	// Columns lists the select list in order; Index maps a lower-cased
	// column name to its position; quoted holds the quoted spellings.
	Columns []string
	quoted  []string
	Index   map[string]int
	keyIdx  []int // select-list positions of the compare-key columns
	keyQuot []string
	// keyBase is the logical base of each compare-key column (empty = not
	// temporal); it decides how a key value is bound.
	keyBase []dialect.LogicalBase
	orderBy string
	filter  string // user WHERE fragment, "" when none
}

// Pos returns the select-list position of a column, or -1.
func (t *tableRef) Pos(column string) int {
	if i, ok := t.Index[strings.ToLower(column)]; ok {
		return i
	}
	return -1
}

// base returns the logical base of the j-th compare-key column.
func (t *tableRef) base(j int) dialect.LogicalBase {
	if j < len(t.keyBase) {
		return t.keyBase[j]
	}
	return 0
}

// newTableRef renders the table reference for a compare plan.
func (e *Endpoint) newTableRef(schema, table string, selectCols, keyCols []string, filter string) (*tableRef, error) {
	ref := &tableRef{
		from:    e.qualifiedName(schema, table),
		Columns: selectCols,
		Index:   make(map[string]int, len(selectCols)),
		filter:  filter,
	}
	parts := make([]string, len(selectCols))
	for i, c := range selectCols {
		parts[i] = e.quote(c)
		ref.Index[strings.ToLower(c)] = i
	}
	ref.selectList = strings.Join(parts, ", ")
	ref.quoted = parts
	ref.keyIdx = make([]int, len(keyCols))
	ref.keyQuot = make([]string, len(keyCols))
	for i, k := range keyCols {
		p := ref.Pos(k)
		if p < 0 {
			return nil, fmt.Errorf("compare key column %q is not in the select list of %s", k, ref.from)
		}
		ref.keyIdx[i] = p
		ref.keyQuot[i] = parts[p]
	}
	ref.orderBy = strings.Join(ref.keyQuot, ", ")
	return ref, nil
}

// bindSeq numbers bind placeholders and collects their arguments in the
// same order, so qmark and numbered styles share one code path.
type bindSeq struct {
	ep   *Endpoint
	n    int
	args []any
}

// tok numbers the next placeholder without binding a value (statement
// templates; the arguments are built separately per row).
func (b *bindSeq) tok() string {
	b.n++
	switch b.ep.Placeholder {
	case PlaceholderDollar:
		return fmt.Sprintf("$%d", b.n)
	case PlaceholderColon:
		return fmt.Sprintf(":%d", b.n)
	default:
		return "?"
	}
}

func (b *bindSeq) add(v any) string {
	b.n++
	b.args = append(b.args, v)
	return b.placeholder()
}

// addKey binds one compare-key value (see keyBind) where its placeholder
// goes.
func (b *bindSeq) addKey(v any, base dialect.LogicalBase) string {
	tok := b.keyTok(base)
	b.args = append(b.args, keyBind(b.ep, v, base))
	return tok
}

// keyTok numbers the placeholder a compare-key value takes (in a statement
// template too): the bare placeholder, or on Oracle the conversion a
// temporal key needs around it.
func (b *bindSeq) keyTok(base dialect.LogicalBase) string {
	b.n++
	if fn, layout, ok := oracleTimeConv(base); ok && b.ep.Family == "oracle" {
		return fn + "(" + b.placeholder() + ", '" + layout + "')"
	}
	return b.placeholder()
}

func (b *bindSeq) placeholder() string {
	switch b.ep.Placeholder {
	case PlaceholderDollar:
		return fmt.Sprintf("$%d", b.n)
	case PlaceholderColon:
		return fmt.Sprintf(":%d", b.n)
	default:
		return "?"
	}
}

// oracleTimeConv is the explicit conversion a temporal key takes on Oracle:
// a value without zone as a TIMESTAMP (exact next to a DATE and a TIMESTAMP
// column alike, whichever side holds which), one with a zone as a TIMESTAMP
// WITH TIME ZONE.
func oracleTimeConv(base dialect.LogicalBase) (fn, layout string, ok bool) {
	switch {
	case base == dialect.LBTimestampTZ:
		return "TO_TIMESTAMP_TZ", "YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM", true
	case isTime(base):
		return "TO_TIMESTAMP", "YYYY-MM-DD HH24:MI:SS.FF6", true
	}
	return "", "", false
}

// keyBind is what a compare-key value is bound as. A time value read from
// Oracle comes back on the UTC clock; bound as a time parameter in a
// comparison it would not match: go-ora sends a parameter whose type the
// statement does not reveal as TIMESTAMP WITH TIME ZONE, and the server
// reads that in the session time zone (the client's), shifting the value by
// the client's offset — a keyset bound then skips rows. The value travels
// as text instead and keyTok converts it explicitly. Other families bind
// the time itself.
func keyBind(ep *Endpoint, v any, base dialect.LogicalBase) any {
	t, isTime := v.(time.Time)
	fn, layout, temporal := oracleTimeConv(base)
	if !isTime || !temporal || ep.Family != "oracle" {
		return v
	}
	if base == dialect.LBTimestampTZ {
		return timeText{t.Format("2006-01-02 15:04:05.000000 -07:00"), fn, layout}
	}
	return timeText{t.Format("2006-01-02 15:04:05.000000"), fn, layout}
}

// timeText is a temporal key value on its way to Oracle as text. A plain
// string would do for the bind; the type lets a script render the literal
// it stands for instead of quoting the text.
type timeText struct {
	text, fn, layout string
}

// Value is what the driver binds.
func (t timeText) Value() (driver.Value, error) { return t.text, nil }

// keyBasesOf lists the logical bases of the compare-key columns.
func keyBasesOf(keyNorms []colNorm) []dialect.LogicalBase {
	out := make([]dialect.LogicalBase, len(keyNorms))
	for j := range keyNorms {
		out[j] = keyNorms[j].base
	}
	return out
}

// rangePredicate renders the key-tuple comparison `key op bound` for op ">"
// (exclusive lower bound) or "<=" (inclusive upper bound). A nil bound
// renders nothing.
func (e *Endpoint) rangePredicate(ref *tableRef, bound []any, op string, b *bindSeq) string {
	if len(bound) == 0 {
		return ""
	}
	if len(ref.keyQuot) == 1 {
		return fmt.Sprintf("%s %s %s", ref.keyQuot[0], op, b.addKey(bound[0], ref.base(0)))
	}
	if !e.ExpandedKey {
		toks := make([]string, len(bound))
		for i := range bound {
			toks[i] = b.addKey(bound[i], ref.base(i))
		}
		return fmt.Sprintf("(%s) %s (%s)", strings.Join(ref.keyQuot, ", "), op, strings.Join(toks, ", "))
	}
	// Lexicographic expansion that stays index friendly. The leading column
	// takes a plain range predicate; the tail columns discriminate inside it:
	//   (a, b) >  (v1, v2)  <=>  a >= v1 AND (a > v1  OR (a = v1 AND b >  v2))
	//   (a, b) <= (v1, v2)  <=>  a <= v1 AND (a < v1  OR (a = v1 AND b <= v2))
	skipOp := ">"
	if op == "<=" {
		skipOp = "<"
	}
	// Number the outer bind first: with "?" placeholders the argument order
	// must follow the SQL text, and the outer term is written first.
	outerTok := b.addKey(bound[0], ref.base(0))
	outer := ">="
	if op == "<=" {
		outer = "<="
	}
	last := len(ref.keyQuot) - 1
	ors := make([]string, 0, len(ref.keyQuot))
	for i := range ref.keyQuot {
		cmp := skipOp // earlier columns: move past this prefix value
		if i == last {
			cmp = op // last column: the bound's own operator
		}
		terms := make([]string, 0, i+1)
		for j := 0; j < i; j++ {
			terms = append(terms, fmt.Sprintf("%s = %s", ref.keyQuot[j], b.addKey(bound[j], ref.base(j))))
		}
		terms = append(terms, fmt.Sprintf("%s %s %s", ref.keyQuot[i], cmp, b.addKey(bound[i], ref.base(i))))
		ors = append(ors, "("+strings.Join(terms, " AND ")+")")
	}
	return fmt.Sprintf("(%s %s %s AND (%s))", ref.keyQuot[0], outer, outerTok, strings.Join(ors, " OR "))
}

// rangeQuery renders the keyset query over the half-open key range
// (lower, upper]. limit <= 0 means no limit (the driven side's range read
// and the tail sweep).
func (e *Endpoint) rangeQuery(ref *tableRef, lower, upper []any, limit int) (string, []any) {
	b := &bindSeq{ep: e}
	var preds []string
	if ref.filter != "" {
		preds = append(preds, "("+ref.filter+")")
	}
	if p := e.rangePredicate(ref, lower, ">", b); p != "" {
		preds = append(preds, p)
	}
	if p := e.rangePredicate(ref, upper, "<=", b); p != "" {
		preds = append(preds, p)
	}
	where := ""
	if len(preds) > 0 {
		where = " WHERE " + strings.Join(preds, " AND ")
	}
	if e.OracleLegacy(context.Background()) {
		// 11g: the outer ROWNUM filter caps the ordered inline view.
		inner := fmt.Sprintf("SELECT %s FROM %s%s ORDER BY %s", ref.selectList, ref.from, where, ref.orderBy)
		if limit > 0 {
			return fmt.Sprintf("SELECT %s FROM (%s) WHERE ROWNUM <= %d", ref.selectList, inner, limit), b.args
		}
		return fmt.Sprintf("SELECT %s FROM (%s)", ref.selectList, inner), b.args
	}
	q := fmt.Sprintf("SELECT %s FROM %s%s ORDER BY %s", ref.selectList, ref.from, where, ref.orderBy)
	if limit > 0 {
		if e.Family == "oracle" {
			q += fmt.Sprintf(" FETCH FIRST %d ROWS ONLY", limit)
		} else {
			q += fmt.Sprintf(" LIMIT %d", limit)
		}
	}
	return q, b.args
}

// lookupQuery renders a point lookup for a batch of key tuples as
// `(k1 = ? AND k2 = ?) OR (...)`. The OR form is used for every dialect on
// purpose: it is the one shape that works on Oracle and on proxies that
// reject row-value IN lists. lock adds FOR UPDATE for check-then-write
// (embedded engines have no row locks: their write transaction serializes
// the whole file instead).
func (e *Endpoint) lookupQuery(ref *tableRef, keys [][]any, lock bool) (string, []any) {
	b := &bindSeq{ep: e}
	ors := make([]string, 0, len(keys))
	for _, k := range keys {
		eqs := make([]string, len(k))
		for i := range k {
			eqs[i] = fmt.Sprintf("%s = %s", ref.keyQuot[i], b.addKey(k[i], ref.base(i)))
		}
		ors = append(ors, "("+strings.Join(eqs, " AND ")+")")
	}
	where := strings.Join(ors, " OR ")
	if ref.filter != "" {
		where = "(" + where + ") AND (" + ref.filter + ")"
	}
	q := fmt.Sprintf("SELECT %s FROM %s WHERE %s", ref.selectList, ref.from, where)
	if lock && e.Family != "sqlite3" && e.Family != "duckdb" {
		q += " FOR UPDATE"
	}
	return q, b.args
}

// countQuery renders `SELECT COUNT(*)` with the table's user filter.
func (e *Endpoint) countQuery(ref *tableRef) string {
	if ref.filter == "" {
		return "SELECT COUNT(*) FROM " + ref.from
	}
	return "SELECT COUNT(*) FROM " + ref.from + " WHERE (" + ref.filter + ")"
}

// querier is satisfied by *sql.DB and *sql.Tx (snapshot mode).
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// beginSnapshot pins a connection and opens a repeatable-read read-only
// transaction so every chunk of the table sees one consistent state. Oracle
// is statement-level consistent only and SQLite/DuckDB reject isolation
// options; those fall back to plain connection reads (reported by the caller).
func beginSnapshot(ctx context.Context, ep *Endpoint, mode string) (querier, func(), error) {
	noop := func() {}
	if !strings.EqualFold(strings.TrimSpace(mode), "consistent") || ep.Family == "oracle" {
		return ep.DB, noop, nil
	}
	conn, err := ep.DB.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	opts := &sql.TxOptions{}
	switch ep.Family {
	case "mysql", "postgres":
		opts.Isolation = sql.LevelRepeatableRead
		opts.ReadOnly = true
	}
	tx, err := conn.BeginTx(ctx, opts)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return tx, func() {
		_ = tx.Rollback()
		_ = conn.Close()
	}, nil
}

// scanRow reads one row into fresh values.
func scanRow(rows *sql.Rows, n int) ([]any, error) {
	vals := make([]any, n)
	ptrs := make([]any, n)
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return nil, err
	}
	return vals, nil
}
