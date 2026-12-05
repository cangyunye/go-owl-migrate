package diff

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zeebo/xxh3"

	"github.com/cangyunye/go-owl-migrate/internal/dialect"
)

// Canonical code prefixes. Two values are equal when their codes are equal,
// independent of how the driver delivered them (int64, decimal text, ...).
const (
	codeNull  = "N"
	codeDec   = "D:"
	codeFloat = "F:"
	codeText  = "S:"
	codeBytes = "B:"
	codeTime  = "T:"
	codeJSON  = "J:"
)

// inlineBytes is the payload size up to which values are coded verbatim;
// anything larger is represented by length + xxh3 so a LOB never has to be
// duplicated into the code string.
const inlineBytes = 4096

// cell is the normalized form of one column value.
type cell struct {
	Code string // canonical equality code
	Text string // display text
	Bind any    // bindable value (used for compare-key cursors)
	Size int
	f    float64 // numeric value when hasF (epsilon comparison)
	hasF bool
}

// colNorm normalizes values of one column.
type colNorm struct {
	base    dialect.LogicalBase
	cross   bool // left/right logical bases differ: compare everything as text
	frac    int  // -1 exact; 0..9 truncates time to that many fractional digits
	trim    bool // strip trailing blanks
	jsonSem bool
	eps     float64
	exact   bool // exact-number type: float64 inputs are re-read as decimals
	tz      bool // compare as an instant (UTC) instead of wall clock
}

func isExactNumeric(b dialect.LogicalBase) bool {
	return b == dialect.LBInt || b == dialect.LBBigInt || b == dialect.LBSmallInt || b == dialect.LBNumeric
}

func isFloat(b dialect.LogicalBase) bool {
	return b == dialect.LBFloat || b == dialect.LBDouble
}

func isBinary(b dialect.LogicalBase) bool {
	return b == dialect.LBBLOB || b == dialect.LBBinary || b == dialect.LBVarBinary
}

func isTime(b dialect.LogicalBase) bool {
	return b == dialect.LBDate || b == dialect.LBTime || b == dialect.LBDatetime ||
		b == dialect.LBTimestamp || b == dialect.LBTimestampTZ
}

// newColNorm derives the normalization rule for one compared column.
func newColNorm(lt dialect.LogicalType, cross bool, opts NormalizeOptions) colNorm {
	c := colNorm{
		base:    lt.Base,
		cross:   cross,
		frac:    precisionDigits(opts.TimePrecision),
		trim:    opts.TrimCharSpaces && lt.Base == dialect.LBChar,
		jsonSem: opts.JSONSemantic && lt.Base == dialect.LBJSON,
		eps:     opts.FloatEpsilon,
		exact:   isExactNumeric(lt.Base),
		tz:      lt.Base == dialect.LBTimestampTZ,
	}
	return c
}

// precisionDigits maps a TimePrecision setting to a fractional-digit count
// (-1 = exact).
func precisionDigits(p string) int {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "", "exact":
		return -1
	case "second", "s", "0":
		return 0
	case "millisecond", "ms", "3":
		return 3
	case "microsecond", "us", "6":
		return 6
	case "nanosecond", "ns", "9":
		return 9
	default:
		return -1
	}
}

// truncateUnit maps a fractional-digit count to a time.Truncate round.
func truncateUnit(frac int) time.Duration {
	switch frac {
	case 0:
		return time.Second
	case 1:
		return 100 * time.Millisecond
	case 2:
		return 10 * time.Millisecond
	case 3:
		return time.Millisecond
	case 4:
		return 100 * time.Microsecond
	case 5:
		return 10 * time.Microsecond
	case 6:
		return time.Microsecond
	case 7:
		return 100 * time.Nanosecond
	case 8:
		return 10 * time.Nanosecond
	default:
		return time.Nanosecond
	}
}

// bindOf converts a scanned value into one that is safe to bind back into a
// key predicate: text-ish []byte becomes string (PostgreSQL would otherwise
// send it as bytea), binary stays []byte.
func bindOf(v any, binary bool) any {
	if b, ok := v.([]byte); ok && !binary {
		return string(b)
	}
	return v
}

// normalize converts one scanned value.
func (c colNorm) normalize(v any) cell {
	var cl cell
	switch x := v.(type) {
	case nil:
		return cell{Code: codeNull, Text: "NULL"}
	case int64:
		cl = decCellText(strconv.FormatInt(x, 10), v)
	case int:
		cl = decCellText(strconv.Itoa(x), v)
	case int32:
		cl = decCellText(strconv.FormatInt(int64(x), 10), v)
	case int16:
		cl = decCellText(strconv.FormatInt(int64(x), 10), v)
	case int8:
		cl = decCellText(strconv.FormatInt(int64(x), 10), v)
	case uint64:
		cl = decCellText(strconv.FormatUint(x, 10), v)
	case uint32:
		cl = decCellText(strconv.FormatUint(uint64(x), 10), v)
	case uint16:
		cl = decCellText(strconv.FormatUint(uint64(x), 10), v)
	case uint8:
		cl = decCellText(strconv.FormatUint(uint64(x), 10), v)
	case bool:
		if x {
			cl = decCellText("1", v)
		} else {
			cl = decCellText("0", v)
		}
	case float64:
		cl = c.fromFloat(x, v)
	case float32:
		cl = c.fromFloat(float64(x), float64(x))
	case []byte:
		if isBinary(c.base) {
			cl = bytesCell(x, v)
		} else {
			cl = c.fromText(string(x), v)
		}
	case string:
		cl = c.fromText(x, v)
	case time.Time:
		cl = c.fromTime(x)
	case json.RawMessage:
		cl = c.fromText(string(x), string(x))
	default:
		cl = c.fromText(fmt.Sprint(v), fmt.Sprint(v))
	}
	if c.cross {
		cl.Code = codeText + cl.Text
	}
	cl.Size = valueSize(v)
	return cl
}

func decCellText(dec string, bind any) cell {
	return cell{Code: codeDec + dec, Text: dec, Bind: bind}
}

func (c colNorm) fromFloat(f float64, v any) cell {
	if c.exact {
		// Oracle hands NUMBER back as float64; the shortest round-trip
		// text is the decimal the server actually holds for practical
		// precision, and it matches the text other drivers return.
		if d, ok := normalizeDecimal(strconv.FormatFloat(f, 'g', -1, 64)); ok {
			return cell{Code: codeDec + d, Text: d, Bind: v, f: f, hasF: true}
		}
	}
	t := strconv.FormatFloat(f, 'g', -1, 64)
	if f == 0 {
		t = "0" // -0 and +0 are one value
	}
	return cell{Code: codeFloat + t, Text: t, Bind: v, f: f, hasF: true}
}

func (c colNorm) fromText(s string, v any) cell {
	if c.exact || isFloat(c.base) {
		// numeric column delivered as text (DECIMAL over the text protocol)
		if d, ok := normalizeDecimal(s); ok {
			return cell{Code: codeDec + d, Text: d, Bind: bindOf(v, false)}
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && isFloat(c.base) {
			return c.fromFloat(f, bindOf(v, false))
		}
	}
	if c.base == dialect.LBJSON {
		return c.jsonCell(s, v)
	}
	if c.trim {
		s = strings.TrimRight(s, " ")
	}
	if len(s) > inlineBytes {
		h := xxh3.HashString(s)
		return cell{Code: fmt.Sprintf("%sh:%d:%016x", codeText, len(s), h),
			Text: truncateText(s, 64) + fmt.Sprintf("…(%d bytes)", len(s)), Bind: bindOf(v, false)}
	}
	return cell{Code: codeText + s, Text: s, Bind: bindOf(v, false)}
}

func (c colNorm) jsonCell(s string, v any) cell {
	text := s
	if c.jsonSem {
		if canon, ok := jsonCanonical(s); ok {
			text = canon
		}
	}
	if len(text) > inlineBytes {
		h := xxh3.HashString(text)
		return cell{Code: fmt.Sprintf("%sh:%d:%016x", codeJSON, len(text), h),
			Text: truncateText(text, 64) + fmt.Sprintf("…(%d bytes)", len(text)), Bind: bindOf(v, false)}
	}
	return cell{Code: codeJSON + text, Text: text, Bind: bindOf(v, false)}
}

func bytesCell(b []byte, v any) cell {
	if len(b) > inlineBytes {
		h := xxh3.Hash(b)
		return cell{Code: fmt.Sprintf("%sh:%d:%016x", codeBytes, len(b), h),
			Text: "0x" + hex.EncodeToString(b[:32]) + fmt.Sprintf("…(%d bytes)", len(b)), Bind: v}
	}
	t := "0x" + hex.EncodeToString(b)
	return cell{Code: codeBytes + hex.EncodeToString(b), Text: t, Bind: v}
}

func (c colNorm) fromTime(t time.Time) cell {
	if c.frac >= 0 {
		t = t.Truncate(truncateUnit(c.frac))
	} else {
		t = t.Round(0) // drop the monotonic reading
	}
	if c.tz {
		t = t.UTC()
	}
	code := codeTime + t.Format("2006-01-02T15:04:05.999999999")
	text := t.Format("2006-01-02 15:04:05.999999999")
	if c.tz {
		code += "Z"
		text += " UTC"
	}
	return cell{Code: code, Text: text, Bind: t}
}

// equal reports whether two cells are equal under the column's rule.
func (c colNorm) equal(a, b cell) bool {
	if a.Code == b.Code {
		return true
	}
	if c.eps > 0 && a.hasF && b.hasF {
		d := math.Abs(a.f - b.f)
		scale := math.Max(1, math.Max(math.Abs(a.f), math.Abs(b.f)))
		return d <= c.eps*scale
	}
	return false
}

// rawEqual is the allocation-free fast path: identical driver values are
// equal under every normalization rule.
func rawEqual(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case int64:
		y, ok := b.(int64)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	case []byte:
		y, ok := b.([]byte)
		return ok && bytes.Equal(x, y)
	case float64:
		y, ok := b.(float64)
		return ok && x == y
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case time.Time:
		y, ok := b.(time.Time)
		return ok && x.Equal(y)
	}
	return false
}

// diffColumns returns the positions where two raw rows differ. Differing
// rows also get their full code vectors so the caller can fingerprint them.
func diffColumns(lv, rv []any, norms []colNorm) (diff []int, lcodes, rcodes []string) {
	for i := range norms {
		if i < len(lv) && i < len(rv) && rawEqual(lv[i], rv[i]) {
			continue
		}
		if !norms[i].equal(norms[i].normalize(lv[i]), norms[i].normalize(rv[i])) {
			diff = append(diff, i)
		}
	}
	if len(diff) == 0 {
		return nil, nil, nil
	}
	lcodes = codesOf(lv, norms)
	rcodes = codesOf(rv, norms)
	return diff, lcodes, rcodes
}

func codesOf(vals []any, norms []colNorm) []string {
	codes := make([]string, len(norms))
	for i := range norms {
		codes[i] = norms[i].normalize(vals[i]).Code
	}
	return codes
}

// fingerprint hashes the code vector of a row: the pre-image used by the
// sync stage to detect rows that changed since the compare.
func fingerprint(codes []string) string {
	h := xxh3.New()
	for _, c := range codes {
		_, _ = h.WriteString(c)
		_, _ = h.WriteString("\x1f")
	}
	return fmt.Sprintf("%016x", h.Sum64())
}

// display converts a cell into a JSON-friendly preview value.
func (cl cell) display(max int) any {
	switch {
	case cl.Code == codeNull:
		return nil
	case strings.HasPrefix(cl.Code, codeDec):
		return json.Number(cl.Text)
	case strings.HasPrefix(cl.Code, codeFloat):
		if cl.hasF && (math.IsNaN(cl.f) || math.IsInf(cl.f, 0)) {
			return cl.Text
		}
		return json.Number(cl.Text)
	default:
		return truncateText(cl.Text, max)
	}
}

func truncateText(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// valueSize estimates the memory held by one scanned value.
func valueSize(v any) int {
	switch x := v.(type) {
	case string:
		return len(x)
	case []byte:
		return len(x)
	case nil:
		return 0
	default:
		return 16
	}
}

// approxSize estimates the memory held by a scanned row.
func approxSize(vals []any) int {
	n := 16 * len(vals)
	for _, v := range vals {
		n += valueSize(v)
	}
	return n
}

// normalizeDecimal canonicalizes a decimal literal: explicit sign, no
// leading zeros, no trailing fractional zeros and no exponent — "10.00",
// "1e1" and "10" all become "10".
func normalizeDecimal(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	neg := false
	switch s[0] {
	case '+':
		s = s[1:]
	case '-':
		neg = true
		s = s[1:]
	}
	if s == "" {
		return "", false
	}
	exp := 0
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		e, err := strconv.Atoi(s[i+1:])
		if err != nil || e > 100000 || e < -100000 {
			return "", false
		}
		exp = e
		s = s[:i]
	}
	intPart, fracPart := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, fracPart = s[:i], s[i+1:]
	}
	if intPart+fracPart == "" {
		return "", false
	}
	for _, p := range []string{intPart, fracPart} {
		for j := 0; j < len(p); j++ {
			if p[j] < '0' || p[j] > '9' {
				return "", false
			}
		}
	}
	digits := intPart + fracPart
	point := len(intPart) + exp
	var out string
	switch {
	case point <= 0:
		out = "0." + strings.Repeat("0", -point) + digits
	case point >= len(digits):
		out = digits + strings.Repeat("0", point-len(digits))
	default:
		out = digits[:point] + "." + digits[point:]
	}
	out = stripZeros(out)
	if out != "0" && neg {
		out = "-" + out
	}
	return out, true
}

func stripZeros(s string) string {
	intPart, fracPart := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, fracPart = s[:i], s[i+1:]
	}
	intPart = strings.TrimLeft(intPart, "0")
	if intPart == "" {
		intPart = "0"
	}
	fracPart = strings.TrimRight(fracPart, "0")
	if fracPart != "" {
		return intPart + "." + fracPart
	}
	return intPart
}

// jsonCanonical re-encodes JSON deterministically (sorted keys, normalized
// numbers) so layout differences between two stores do not count as diffs.
func jsonCanonical(s string) (string, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", false
	}
	var b strings.Builder
	if !writeCanonical(&b, v) {
		return "", false
	}
	return b.String(), true
}

func writeCanonical(b *strings.Builder, v any) bool {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case json.Number:
		if d, ok := normalizeDecimal(string(x)); ok {
			b.WriteString(d)
			return true
		}
		return false
	case string:
		e, err := json.Marshal(x)
		if err != nil {
			return false
		}
		b.Write(e)
	case []any:
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if !writeCanonical(b, item) {
				return false
			}
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			e, err := json.Marshal(k)
			if err != nil {
				return false
			}
			b.Write(e)
			b.WriteByte(':')
			if !writeCanonical(b, x[k]) {
				return false
			}
		}
		b.WriteByte('}')
	default:
		return false
	}
	return true
}

// ── typed cursor values ──
// The compare cursor is the last consumed key of the driving side. It is
// persisted per chunk with Go type tags so a resumed run can bind it again.

type cursorVal struct {
	T string `json:"t"`
	V string `json:"v"`
}

func encodeCursor(binds []any) (string, error) {
	out := make([]cursorVal, len(binds))
	for i, v := range binds {
		switch x := v.(type) {
		case nil:
			out[i] = cursorVal{T: "n"}
		case int64:
			out[i] = cursorVal{T: "i", V: strconv.FormatInt(x, 10)}
		case float64:
			out[i] = cursorVal{T: "f", V: strconv.FormatFloat(x, 'g', -1, 64)}
		case bool:
			out[i] = cursorVal{T: "o", V: strconv.FormatBool(x)}
		case []byte:
			out[i] = cursorVal{T: "b", V: hex.EncodeToString(x)}
		case time.Time:
			out[i] = cursorVal{T: "t", V: x.Format(time.RFC3339Nano)}
		default:
			out[i] = cursorVal{T: "s", V: fmt.Sprint(v)}
		}
	}
	b, err := json.Marshal(out)
	return string(b), err
}

func decodeCursor(s string) ([]any, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var in []cursorVal
	if err := json.Unmarshal([]byte(s), &in); err != nil {
		return nil, fmt.Errorf("decode compare cursor: %w", err)
	}
	out := make([]any, len(in))
	for i, c := range in {
		switch c.T {
		case "n":
			out[i] = nil
		case "i":
			n, err := strconv.ParseInt(c.V, 10, 64)
			if err != nil {
				return nil, err
			}
			out[i] = n
		case "f":
			f, err := strconv.ParseFloat(c.V, 64)
			if err != nil {
				return nil, err
			}
			out[i] = f
		case "o":
			out[i] = c.V == "true"
		case "b":
			b, err := hex.DecodeString(c.V)
			if err != nil {
				return nil, err
			}
			out[i] = b
		case "t":
			t, err := time.Parse(time.RFC3339Nano, c.V)
			if err != nil {
				return nil, err
			}
			out[i] = t
		default:
			out[i] = c.V
		}
	}
	return out, nil
}
