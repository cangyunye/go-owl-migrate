package diff

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cangyunye/go-owl-migrate/internal/dialect"
)

// oracleLiteralMax is the longest string literal Oracle accepts in a SQL
// statement; longer values are concatenated in chunks.
const oracleLiteralMax = 4000

// oracleLiteralChunk leaves room for multibyte characters, which count as
// up to four bytes each.
const oracleLiteralChunk = 1000

// sqlLiteral renders a Go value as a SQL literal of the database family.
// Used for the reviewable sync scripts and the rollback files; the
// executing path binds its parameters instead.
func sqlLiteral(v any, family string) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		if family == "oracle" {
			if x {
				return "1"
			}
			return "0"
		}
		if x {
			return "TRUE"
		}
		return "FALSE"
	case time.Time:
		// SQLite has no TIMESTAMP literal syntax; its drivers read the text.
		if family == "sqlite3" {
			return "'" + x.Format("2006-01-02 15:04:05.999999") + "'"
		}
		return "TIMESTAMP '" + x.Format("2006-01-02 15:04:05.999999") + "'"
	case []byte:
		return binaryLiteral(x, family)
	case string:
		return stringLiteral(x, family)
	default:
		return stringLiteral(fmt.Sprint(v), family)
	}
}

// timeLiteral renders a time value for a column of a logical base. A time of
// day loses the placeholder date the driver puts on it (pgx reads a TIME as
// "0000-01-01 15:04:05", which no TIMESTAMP literal may carry), and an
// instant keeps its offset: a bare TIMESTAMP literal is read in the session
// time zone, so the undo of a TIMESTAMPTZ write would drift in any other
// session.
func timeLiteral(t time.Time, family string, base dialect.LogicalBase) string {
	switch {
	case base == dialect.LBTime:
		if _, offset := t.Zone(); offset != 0 { // TIME WITH TIME ZONE keeps its offset
			return "TIME '" + t.Format("15:04:05.999999 -07:00") + "'"
		}
		return "TIME '" + t.Format("15:04:05.999999") + "'"
	case base == dialect.LBTimestampTZ && family == "oracle":
		return "TO_TIMESTAMP_TZ('" + t.Format("2006-01-02 15:04:05.000000 -07:00") +
			"', 'YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM')"
	case base == dialect.LBTimestampTZ:
		return "TIMESTAMP '" + t.Format("2006-01-02 15:04:05.999999 -07:00") + "'"
	}
	return sqlLiteral(t, family)
}

// stringLiteral quotes text for the family. Scripts are written one
// statement per line, so a line break is escaped where the family has an
// escape for it; the other families take it verbatim inside the quotes.
func stringLiteral(s, family string) string {
	if family == "oracle" && len(s) > oracleLiteralMax {
		return oracleLongLiteral(s)
	}
	if family != "mysql" {
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	// MySQL reads backslashes in a string literal as escapes (the default
	// sql_mode); the scripts state that they rely on it.
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for _, r := range s {
		switch r {
		case '\'':
			b.WriteString("''")
		case '\\':
			b.WriteString(`\\`)
		case 0:
			b.WriteString(`\0`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case 0x1a:
			b.WriteString(`\Z`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// oracleLongLiteral renders text longer than a literal Oracle accepts:
// TO_CLOB chunks joined by concatenation.
func oracleLongLiteral(s string) string {
	var b strings.Builder
	for len(s) > 0 {
		n := min(len(s), oracleLiteralChunk)
		for n < len(s) && !utf8.RuneStart(s[n]) {
			n-- // never cut a multibyte character
		}
		if b.Len() > 0 {
			b.WriteString(" || ")
		}
		b.WriteString("TO_CLOB('" + strings.ReplaceAll(s[:n], "'", "''") + "')")
		s = s[n:]
	}
	return b.String()
}

// binaryLiteral renders bytes in the family's binary notation.
func binaryLiteral(b []byte, family string) string {
	hex := strings.ToUpper(hex.EncodeToString(b))
	switch family {
	case "mysql":
		return "X'" + hex + "'"
	case "oracle":
		return "HEXTORAW('" + hex + "')"
	case "postgres":
		return "'\\x" + hex + "'::bytea"
	default: // SQLite, DuckDB
		return "X'" + hex + "'"
	}
}
