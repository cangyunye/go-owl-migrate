package plancheck

import (
	"database/sql"
	"strings"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/dbconn"
)

// openDB opens a plain connection for probing. Channel and agent-jars
// settings from the config are honored, so agent-channel dialects probe
// exactly like they would run. Package-level var purely as a test seam so
// unit tests can inject an in-process database; production never reassigns it.
var openDB = func(cfg config.DBConfig) (*sql.DB, error) { return dbconn.Open(cfg) }

// isMySQLFamily classifies a dialect for quoting. It delegates to
// dbconn.Family — the same classifier the exporter and generator use — so a
// type registered via owljdbc.profiles (arbitrary name, declared family) is
// probed with the same quoting it will run with; a local suffix-matching copy
// would silently diverge on registered names like "mydb1" (family mysql).
func isMySQLFamily(t string) bool {
	return dbconn.Family(t) == "mysql"
}

func isOracleFamily(t string) bool {
	return dbconn.Family(t) == "oracle"
}

// isQuoteable reports whether quoteIdent has a quoting rule for the dialect —
// i.e. a known wire family. Unknown names stay unquoted and fail loudly at
// the probe (Family's postgres fallback must not make them look quoteable).
func isQuoteable(t string) bool {
	f, known := dbconn.KnownFamily(t)
	switch f {
	case "mysql", "oracle", "postgres", "sqlite3", "duckdb":
		return known
	}
	return false
}

// quoteIdent quotes one identifier for the dialect family: backticks for the
// MySQL wire, double quotes elsewhere (Oracle/PG/SQLite/DuckDB). Names are
// used verbatim from the metadata — no case folding — so the probe hits the
// same object the export would.
func quoteIdent(dialect, name string) string {
	if isMySQLFamily(dialect) {
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// quoteQualified quotes "schema.table"; embedded databases have no schema
// namespace, so their part is dropped.
func quoteQualified(dialect, schema, table string) string {
	if !isQuoteable(dialect) {
		return schema + "." + table // unknown dialect: unquoted, probe will fail loudly
	}
	if schema == "" || strings.EqualFold(dialect, "sqlite3") || strings.EqualFold(dialect, "duckdb") {
		return quoteIdent(dialect, table)
	}
	return quoteIdent(dialect, schema) + "." + quoteIdent(dialect, table)
}
