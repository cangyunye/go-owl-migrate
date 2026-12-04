// Package dbconn centralizes database connection handling: driver selection,
// DSN post-processing and connection pool configuration.
package dbconn

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/registry"
	"github.com/cangyunye/owljdbc"
)

// Family classifies a database type into its wire-protocol family.
// PanWeiDB always uses the PostgreSQL wire protocol regardless of SQL mode.
// Externally registered owljdbc profiles (config owljdbc.profiles) take
// precedence: their declared family drives metadata/dialect/placeholder
// normalization for agent-only types.
func Family(dbType string) string {
	f, _ := familyOf(dbType)
	return f
}

// KnownFamily reports the wire family plus whether dbType is one of the
// built-in product types or a registered owljdbc profile. Family's postgres
// fallback for unknown names is a *behavior* default; callers that need to
// distinguish "unknown dialect" (quoting probes, capability checks) use this.
func KnownFamily(dbType string) (string, bool) { return familyOf(dbType) }

func familyOf(dbType string) (string, bool) {
	t := strings.ToLower(strings.TrimSpace(dbType))
	if f := owljdbc.ProfileFamily(t); f != "" {
		return f, true
	}
	t = registry.Normalize(t)
	switch {
	case t == "panweidb" || strings.HasPrefix(t, "panweidb-") ||
		t == "opengaussdb" || strings.HasPrefix(t, "opengaussdb-"):
		// PanWeiDB always uses the PostgreSQL wire protocol regardless of its
		// -mysql/-oracle SQL-mode suffix.
		return "postgres", true
	case t == "mysql" || t == "mariadb" || strings.HasSuffix(t, "-mysql"):
		return "mysql", true
	case t == "oracle" || strings.HasSuffix(t, "-oracle") || t == "dm" || t == "timesten":
		// 达梦/TimesTen 走 Oracle 风格字典与绑定语义（agent 通道下由 sidecar
		// 把 :N 改写为 JDBC 的 ?）。
		return "oracle", true
	case t == "kingbase" || t == "greenplum" || strings.HasSuffix(t, "-postgres"):
		return "postgres", true
	case t == "sqlite3":
		return "sqlite3", true
	case t == "duckdb":
		return "duckdb", true
	default:
		return "postgres", false
	}
}

var knownTypes = map[string]bool{
	"mysql": true, "mariadb": true, "postgres": true, "postgresql": true,
	"oracle": true, "sqlite3": true, "duckdb": true,
	"opengaussdb": true, "opengaussdb-oracle": true, "opengaussdb-mysql": true,
	"panweidb": true, "panweidb-mysql": true, "panweidb-oracle": true,
	"goldendb-mysql": true, "goldendb-oracle": true,
	"oceanbase-mysql": true, "oceanbase-oracle": true,
}

// driverName maps a database type to the registered database/sql driver.
func driverName(dbType string) (string, error) {
	t := registry.Normalize(strings.ToLower(strings.TrimSpace(dbType)))
	if !knownTypes[t] {
		return "", fmt.Errorf("unsupported database type: %s", dbType)
	}
	switch t {
	case "opengaussdb", "opengaussdb-oracle", "opengaussdb-mysql",
		"panweidb", "panweidb-mysql", "panweidb-oracle":
		// openGauss and PanWeiDB (openGauss-derived) use the dedicated
		// openGauss driver — a lib/pq fork adding openGauss SHA256/SM3
		// password auth — while still speaking the PostgreSQL wire protocol.
		return "opengauss", nil
	}
	switch Family(t) {
	case "mysql":
		return "mysql", nil
	case "oracle":
		return "oracle", nil
	case "sqlite3":
		return "sqlite3", nil
	case "duckdb":
		return "duckdb", nil
	default:
		return "postgres", nil
	}
}

// Open opens a database connection for the configured type and applies pool
// settings. The channel is decided by cfg.Channel (native-first; see
// resolveChannel): the native path keeps the pre-channel behavior, including
// Oracle-family DSN post-processing for LOB-friendly streaming.
func Open(cfg config.DBConfig) (*sql.DB, error) {
	ch, err := resolveChannel(cfg, DriverLinked)
	if err != nil {
		return nil, err
	}
	if ch == ChannelAgent {
		return openAgentChannel(cfg)
	}
	return openNative(cfg)
}

// openNative opens the connection through the compiled-in native drivers.
func openNative(cfg config.DBConfig) (*sql.DB, error) {
	name := registry.Normalize(strings.ToLower(strings.TrimSpace(cfg.Type)))

	var (
		driver string
		dsn    string
		err    error
	)
	if name == "oceanbase-oracle" {
		driver, dsn, err = resolveOceanBaseOracleDriver(cfg)
		if err != nil {
			return nil, err
		}
	} else {
		driver, err = driverName(cfg.Type)
		if err != nil {
			return nil, err
		}
		dsn = cfg.DSN
		if Family(name) == "oracle" {
			dsn = InjectOracleParams(dsn)
		}
	}

	if !DriverLinked(driver) {
		if tag, ok := driverBuildTag[driver]; ok {
			return nil, fmt.Errorf("database/sql driver %q is not compiled into this binary (type %q); rebuild with -tags %s", driver, name, tag)
		}
		return nil, fmt.Errorf("database/sql driver %q is not linked into this binary", driver)
	}

	dsn = injectEncodingDefaults(name, driver, dsn)

	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	ConfigurePool(db, cfg)

	if name == "oceanbase-mysql" {
		if verr := verifyOceanBaseCompatMode(db, cfg); verr != nil {
			db.Close()
			return nil, verr
		}
	}
	return db, nil
}

// InjectOracleParams sets go-ora streaming defaults required for memory-bounded
// export of tables containing LOBs:
//
//	PREFETCH_ROWS=25 — go-ora materializes every LOB of a prefetched batch, so a
//	large prefetch retains many BLOBs before rows are scanned.
//	LOB FETCH=POST  — lazy LOB loading keeps large LOB columns from dominating
//	row fetches.
//
// Values already present in the DSN (any spelling/case) are left untouched.
func InjectOracleParams(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return dsn
	}
	q := u.Query()
	has := func(names ...string) bool {
		for k := range q {
			up := strings.ToUpper(k)
			for _, n := range names {
				if up == n {
					return true
				}
			}
		}
		return false
	}
	if !has("PREFETCH_ROWS", "PREFETCH ROWS") {
		q.Set("PREFETCH_ROWS", "25")
	}
	if !has("LOB FETCH", "LOB_FETCH", "LOBFETCH") {
		q.Set("LOB FETCH", "POST")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// InjectPGSearchPath bakes search_path into a PostgreSQL-family DSN. A plain
// "SET search_path" only affects one pooled connection, so it must be part of
// the startup parameters. URL and keyword/value DSN formats are both handled;
// an existing search_path setting always wins.
func InjectPGSearchPath(dsn, schema string) string {
	schema = strings.TrimSpace(schema)
	if schema == "" {
		return dsn
	}
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return dsn
		}
		q := u.Query()
		for k := range q {
			if strings.EqualFold(k, "search_path") {
				return dsn
			}
		}
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		return u.String()
	}
	for _, kv := range strings.Fields(dsn) {
		if strings.HasPrefix(strings.ToLower(kv), "search_path=") {
			return dsn
		}
	}
	return dsn + " search_path=" + pgQuoteLiteral(schema)
}

func pgQuoteLiteral(s string) string {
	simple := true
	for _, r := range s {
		if !(r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			simple = false
			break
		}
	}
	if simple {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// OracleSupportsRowLimiting reports whether the Oracle server understands the
// 12c row limiting syntax (OFFSET ... FETCH NEXT). Oracle 11g requires ROWNUM
// wrappers instead.
func OracleSupportsRowLimiting(ctx context.Context, db *sql.DB) bool {
	var one int
	err := db.QueryRowContext(ctx, "SELECT 1 FROM DUAL OFFSET 0 ROWS FETCH NEXT 1 ROWS ONLY").Scan(&one)
	return err == nil && one == 1
}

// ConfigurePool applies connection pool settings from config with sensible
// defaults.
func ConfigurePool(db *sql.DB, cfg config.DBConfig) {
	maxOpen := cfg.Pool.MaxOpenConns
	if maxOpen <= 0 {
		maxOpen = 10
	}
	db.SetMaxOpenConns(maxOpen)

	maxIdle := cfg.Pool.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = 5
	}
	if maxIdle > maxOpen {
		maxIdle = maxOpen
	}
	db.SetMaxIdleConns(maxIdle)

	if d, err := ParseDuration(cfg.Pool.ConnMaxLifetime, 30*time.Minute); err == nil {
		db.SetConnMaxLifetime(d)
	}
	if d, err := ParseDuration(cfg.Pool.ConnMaxIdleTime, 5*time.Minute); err == nil {
		db.SetConnMaxIdleTime(d)
	}
}

// ParseDuration parses a duration string, returning fallback if empty.
func ParseDuration(s string, fallback time.Duration) (time.Duration, error) {
	if s == "" {
		return fallback, nil
	}
	return time.ParseDuration(s)
}

// buildTagDriver names a database/sql driver that is linked into the binary
// only when its build tag is set (see driver_ob.go / driver_og.go).
type buildTagDriver struct {
	driver string // database/sql driver name
	tag    string // build tag that links it
}

// optionalDrivers lists the build-tag-gated drivers in display order. The
// lookup map below is derived from it so the two cannot drift apart.
var optionalDrivers = []buildTagDriver{
	{driver: "opengauss", tag: "og"},
	{driver: "oboracle", tag: "ob"},
	{driver: "sqlite3", tag: "sqlite3"},
	{driver: "duckdb", tag: "duckdb"},
}

// baseDrivers are the drivers of the always-compiled dialects; they register
// from blank imports in the command packages.
var baseDrivers = []string{"postgres", "mysql", "oracle"}

// driverBuildTag maps database/sql driver names to the build tag that links them.
var driverBuildTag = func() map[string]string {
	m := make(map[string]string, len(optionalDrivers))
	for _, d := range optionalDrivers {
		m[d.driver] = d.tag
	}
	return m
}()

// DriverStatus reports one database/sql driver this tool can select, and
// whether this binary links it.
type DriverStatus struct {
	Driver string
	Tag    string // build tag that links it; empty when always compiled in
	Linked bool
}

// DriverReport lists every driver Open can select, in display order, with its
// linkage state. Drivers registered by dependencies but never selected by this
// tool are omitted — connection aliases such as "mogdb"/"oceanbase", and the
// "sqlite" driver of the pure-Go modernc.org/sqlite that arrives transitively —
// so the report answers "which databases can this binary reach?".
func DriverReport() []DriverStatus {
	out := make([]DriverStatus, 0, len(baseDrivers)+len(optionalDrivers))
	for _, d := range baseDrivers {
		out = append(out, DriverStatus{Driver: d, Linked: DriverLinked(d)})
	}
	for _, d := range optionalDrivers {
		out = append(out, DriverStatus{Driver: d.driver, Tag: d.tag, Linked: DriverLinked(d.driver)})
	}
	return out
}

// DriverLinked reports whether the named database/sql driver is registered in
// this binary. A false result is what an Open call rejects with a
// "rebuild with -tags X" error, and what `owl-migrate version` reports.
func DriverLinked(driver string) bool {
	for _, d := range sql.Drivers() {
		if d == driver {
			return true
		}
	}
	return false
}
