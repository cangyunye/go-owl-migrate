package config

import (
	"net/url"
	"regexp"
	"strings"
)

var mysqlDSNPassword = regexp.MustCompile(`^([^:@/]+):([^@]*)@`)

// kvPasswordKey locates the password key in key-value DSN shapes: pg-kv
// (space-separated "host=h ... password=p ...") and kv ("k=v;password=p").
// The lookbehind anchor keeps it from matching keys like "sslpassword" or a
// URL query's "&password=" (the URL branch owns those).
var kvPasswordKey = regexp.MustCompile(`(?:^|[;\s])(?i:password|pwd)=`)

// MaskDSN replaces the password embedded in a DSN with asterisks. URL-form
// DSNs are parsed; MySQL native-form DSNs (user:pass@tcp(host)/db) and the
// key-value shapes (pg-kv "host=h password=p ...", kv "k=v;password=p") are
// handled by pattern. Unrecognized forms are returned unchanged so masking
// never destroys an opaque DSN.
func MaskDSN(dsn string) string {
	return ReplaceDSNPassword(dsn, "******")
}

// ReplaceDSNPassword swaps the password embedded in a DSN for an arbitrary
// replacement (mask for display, credential sentinel for the plan protocol).
// Unrecognized DSN shapes are returned unchanged.
func ReplaceDSNPassword(dsn, repl string) string {
	if dsn == "" {
		return dsn
	}
	if m := mysqlDSNPassword.FindStringSubmatch(dsn); m != nil && !strings.HasPrefix(m[2], "//") {
		// m[2] starting with "//" means we matched a scheme like
		// "postgres://u", not a native MySQL DSN; let url.Parse handle that below.
		return m[1] + ":" + repl + "@" + dsn[len(m[0]):]
	}
	if u, err := url.Parse(dsn); err == nil && u.User != nil {
		if _, has := u.User.Password(); has {
			// Splice the replacement into the original string; re-serializing u
			// would percent-encode it. The userinfo ends at the first path/query
			// fragment character, so an "@" inside query params is never mistaken
			// for the userinfo separator.
			base := strings.Index(dsn, "://") + 3
			userinfo := dsn[base:]
			if end := strings.IndexAny(userinfo, "/?#"); end >= 0 {
				userinfo = userinfo[:end]
			}
			at := strings.LastIndex(userinfo, "@")
			colon := strings.Index(userinfo[:at], ":")
			if at > 0 && colon >= 0 {
				return dsn[:base+colon] + ":" + repl + dsn[base+at:]
			}
		}
	}
	if out, ok := replaceKVPassword(dsn, repl); ok {
		return out
	}
	return dsn
}

// replaceKVPassword swaps the value of the password/pwd key (case-insensitive)
// in a key-value DSN, preserving the surrounding quoting style. ok=false when
// no password key with a value is present.
func replaceKVPassword(dsn, repl string) (string, bool) {
	loc := kvPasswordKey.FindStringIndex(dsn)
	if loc == nil {
		return dsn, false
	}
	valStart := loc[1]
	rest := dsn[valStart:]
	if rest == "" {
		return dsn, false
	}
	if q := rest[0]; q == '"' || q == '\'' {
		end := strings.IndexByte(rest[1:], q)
		if end < 0 {
			return dsn, false
		}
		return dsn[:valStart+1] + repl + rest[end+1:], true
	}
	end := strings.IndexAny(rest, " ;")
	if end < 0 {
		return dsn[:valStart] + repl, true
	}
	return dsn[:valStart] + repl + rest[end:], true
}
