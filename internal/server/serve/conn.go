package serve

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/datasource"
	"github.com/cangyunye/go-owl-migrate/internal/dsnfields"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor"
	"github.com/cangyunye/go-owl-migrate/internal/service"

	"github.com/cangyunye/go-owl-migrate/internal/dbconn"
	"github.com/cangyunye/owljdbc"

	"github.com/cangyunye/go-owl-migrate/internal/owlagent"
)

// metadataFingerprint captures the source a loaded schema model came from:
// which metadata source (csv/xlsx path) and which endpoint identity (type,
// machine, database, schema, user) it was extracted from.
type metadataFingerprint struct {
	MetaType   string
	CSVPath    string
	XLSXPath   string
	SourceType string
	User       string
	Host       string
	Port       string
	Database   string
	Schema     string
}

// fingerprintOf resolves the metadata source and endpoint identity of cfg. The
// DSN goes through connIdentityOf, so a password change (same database) does
// not change the fingerprint, and a `datasource:<name>` reference fingerprints
// the same as its resolved endpoint (the profile's *name* is deliberately not
// part of it: two references reaching one endpoint are one source).
func (s *Server) fingerprintOf(cfg *config.Config) metadataFingerprint {
	if cfg == nil {
		return metadataFingerprint{}
	}
	id := s.connIdentityOf(cfg.Source)
	return metadataFingerprint{
		MetaType:   cfg.Metadata.Type,
		CSVPath:    cfg.Metadata.CSV.Path,
		XLSXPath:   cfg.Metadata.XLSX.Path,
		SourceType: id.Type,
		User:       id.User,
		Host:       id.Host,
		Port:       id.Port,
		Database:   id.Database,
		Schema:     id.Schema,
	}
}

// staleAgainst reports whether a model extracted with fingerprint f no longer
// describes the source the current config points at. Only fields the current
// config actually specifies are compared: a config that omits a section (a
// partial PUT, metadata from CSV with no source) must not invalidate a model
// that was loaded from it.
func (f metadataFingerprint) staleAgainst(cur metadataFingerprint) bool {
	changed := func(loaded, now string) bool { return now != "" && loaded != now }
	return changed(f.MetaType, cur.MetaType) ||
		changed(f.CSVPath, cur.CSVPath) ||
		changed(f.XLSXPath, cur.XLSXPath) ||
		changed(f.SourceType, cur.SourceType) ||
		changed(f.User, cur.User) ||
		changed(f.Host, cur.Host) ||
		changed(f.Port, cur.Port) ||
		changed(f.Database, cur.Database) ||
		changed(f.Schema, cur.Schema)
}

// connIdentity is the password-free identity of one configured endpoint. The
// browser only ever holds masked DSNs (and data-source references), so it is
// resolved server-side; it lets the UI tell apart endpoints that share a
// dialect but differ by machine, database, schema or user — the difference
// between "postgres" and "postgres: appuser@10.0.0.9:5432/appdb (public)".
type connIdentity struct {
	Type     string `json:"type,omitempty"`
	Ref      string `json:"ref,omitempty"` // data-source profile name, when the DSN is a reference
	User     string `json:"user,omitempty"`
	Host     string `json:"host,omitempty"`
	Port     string `json:"port,omitempty"`
	Database string `json:"database,omitempty"`
	Schema   string `json:"schema,omitempty"`
	// Label is the line the UI shows first: "user@host:port/database", or the
	// file path for an embedded database. Empty when the DSN yields nothing.
	Label string `json:"label,omitempty"`
}

// connIdentityOf resolves a configured endpoint into its display identity. A
// data-source reference is expanded first (its stored schema fills in an empty
// configured one); a DSN that cannot be parsed still yields type and schema so
// the UI degrades to what it knows instead of showing nothing.
func (s *Server) connIdentityOf(cfg config.DBConfig) connIdentity {
	id := connIdentity{Type: cfg.Type, Schema: strings.TrimSpace(cfg.Schema)}
	dsn := strings.TrimSpace(cfg.DSN)
	if datasource.IsRef(dsn) {
		id.Ref = datasource.RefName(dsn)
		if resolved, refSchema, err := s.resolveDSNRef(dsn); err == nil {
			dsn = resolved
			if id.Schema == "" {
				id.Schema = strings.TrimSpace(refSchema)
			}
		}
	}
	if dsn == "" {
		return id
	}
	f, err := dsnfields.Decompose(cfg.Type, dsn)
	if err != nil {
		return id
	}
	id.User, id.Host, id.Port, id.Database = f.Username, f.Host, f.Port, f.Database
	id.Label = connLabel(f)
	return id
}

// connLabel renders the endpoint's primary identity line, dropping empty parts:
// "user@host:port/database" for a network endpoint, the path for a file one.
func connLabel(f *dsnfields.Fields) string {
	if f.Host == "" {
		return f.Database
	}
	host := f.Host
	if f.Port != "" {
		host += ":" + f.Port
	}
	if f.Database != "" {
		host += "/" + f.Database
	}
	if f.Username != "" {
		return f.Username + "@" + host
	}
	return host
}

// resolveDSNRef expands a "datasource:<name>" token into its stored plaintext
// DSN (and default schema) so endpoints like connection-test and metadata-load
// can connect without the browser ever holding the secret. A plain DSN is
// returned unchanged with an empty schema.
func (s *Server) resolveDSNRef(dsn string) (resolved, schema string, err error) {
	if !datasource.IsRef(dsn) {
		return dsn, "", nil
	}
	store, err := s.dsStore()
	if err != nil {
		return "", "", err
	}
	_, schema, resolved, err = store.Resolve(datasource.RefName(dsn))
	return resolved, schema, err
}

// handleTestConn attempts to open and ping a database connection from the
// submitted DSN, returning whether it is reachable. Used by the config page's
// handleTestConn tests database connectivity and lists available schemas for the
// "test connection" button.
func (s *Server) handleTestConn(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Type           string `json:"type"`
		DSN            string `json:"dsn"`
		Schema         string `json:"schema"`
		ConnectTimeout string `json:"connect_timeout"`
		Channel        string `json:"channel"`        // auto | native | agent
		CompatMode     string `json:"compat_mode"`    // mysql | oracle
		AgentJarsDir   string `json:"agent_jars_dir"` // optional unsaved form override
		// Fields + EditName implement the edit form's "leave password blank to
		// keep it": structured form fields are tested as-is, with the blank
		// password recovered from the named data source server-side — instead
		// of silently testing the stored DSN and reporting success for values
		// the user just changed.
		Fields   *dsnfields.Fields `json:"fields"`
		EditName string            `json:"edit_name"`
	}
	if !decodeJSON(w, r, &req, maxBodyBytes) {
		return
	}
	if req.Fields != nil {
		merged := *req.Fields
		if merged.Password == "" && strings.TrimSpace(req.EditName) != "" {
			old, err := s.datasourcePasswordFor(strings.TrimSpace(req.EditName))
			if err != nil {
				writeError(w, http.StatusBadRequest, "data source: "+err.Error())
				return
			}
			merged.Password = old
		}
		built, berr := dsnfields.Build(req.Type, merged, "")
		if berr != nil {
			writeError(w, http.StatusBadRequest, "build dsn: "+berr.Error())
			return
		}
		req.DSN = built
	}
	if req.Type == "" || req.DSN == "" {
		writeError(w, http.StatusBadRequest, "type and dsn are required")
		return
	}
	dsn, refSchema, refCh, refCompat, refJarsDir, err := s.resolveDSNRefFull(req.DSN)
	if err != nil {
		writeError(w, http.StatusBadRequest, "data source: "+err.Error())
		return
	}
	if req.Schema == "" {
		req.Schema = refSchema
	}
	if req.Channel == "" {
		req.Channel = refCh
	}
	if req.CompatMode == "" {
		req.CompatMode = refCompat
	}
	agentCfg := s.globalAgent()
	if strings.TrimSpace(req.AgentJarsDir) != "" {
		agentCfg.JarsDir = strings.TrimSpace(req.AgentJarsDir)
	} else if refJarsDir != "" {
		agentCfg.JarsDir = refJarsDir
	}

	// 通道决策与 CLI 同源（dbconn.ResolveChannel）：agent/auto 时使用全局
	// agent 段 + 表单/数据源覆盖的 jars_dir。
	cfg := config.DBConfig{
		Type:           req.Type,
		DSN:            dsn,
		Schema:         req.Schema,
		ConnectTimeout: req.ConnectTimeout,
		Channel:        req.Channel,
		CompatMode:     req.CompatMode,
		Agent:          agentCfg,
	}
	ch, err := dbconn.ResolveChannel(cfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if ch == dbconn.ChannelAgent {
		// agent 路径先备齐 sidecar jar（可自动下载），让"测试连接"就暴露问题。
		if _, err := owlagent.EnsureAgentJar(owljdbc.JarSearchDirs(cfg.Agent.JarsDir), cfg.Agent.AgentJar); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	timeout := time.Duration(0)
	if d, err := time.ParseDuration(cfg.ConnectTimeout); err == nil && d > 0 {
		timeout = d
	} else {
		timeout = 15 * time.Second
	}

	db, err := service.OpenDB(cfg)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               false,
			"error":            "connect failed: " + err.Error(),
			"resolved_channel": ch,
			"hint":             connErrorHint(req.Type, ch, err),
		})
		return
	}
	defer db.Close()

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               false,
			"error":            "ping failed: " + err.Error(),
			"resolved_channel": ch,
			"hint":             connErrorHint(req.Type, ch, err),
		})
		return
	}

	// Listing existing schemas is best-effort: a failure here must not turn a
	// successful connection into a failure, it just means no schema list.
	schemas, _ := extractor.ListSchemas(db, req.Type)

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"resolved_channel": ch,
		"latency":          time.Since(start).Milliseconds(),
		"schemas":          schemas,
	})
}

func (s *Server) resolveDSNRefFull(raw string) (dsn, schema, channel, compatMode, agentJarsDir string, err error) {
	if !datasource.IsRef(raw) {
		return raw, "", "", "", "", nil
	}
	store, err := s.dsStore()
	if err != nil {
		return "", "", "", "", "", err
	}
	rec, err := store.ResolveRecord(datasource.RefName(raw))
	if err != nil {
		return "", "", "", "", "", err
	}
	return rec.DSN, rec.Schema, rec.Channel, rec.CompatMode, rec.AgentJarsDir, nil
}

// datasourcePasswordFor recovers the stored password of a data source so an
// edit-form test can fill the blank password server-side (the browser never
// sees it).
func (s *Server) datasourcePasswordFor(name string) (string, error) {
	_, _, dsn, _, _, err := s.resolveDSNRefFull(name)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(dsn) == "" {
		return "", fmt.Errorf("data source %q not found", name)
	}
	f, err := dsnfields.Decompose("", dsn)
	if err != nil {
		return "", fmt.Errorf("parse stored DSN: %w", err)
	}
	return f.Password, nil
}

func connErrorHint(dbType, channel string, err error) string {
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "no jar matching"):
		return "缺少对应 JDBC 驱动 JAR：请前往「驱动与方案」(#/drivers) 页面上传该数据库的 .jar 文件，并确认文件命名符合预期 glob。"
	case strings.Contains(msg, "rebuild with -tags") || strings.Contains(msg, "unsupported database type"):
		return "当前二进制未编译该库的 native 驱动：请将「连接通道」切为 auto 或 agent，并前往「驱动与方案」(#/drivers) 上传 JDBC 驱动 JAR。"
	case strings.Contains(msg, "java") && (strings.Contains(msg, "not found") || strings.Contains(msg, "executable")):
		return "未检测到 Java 运行环境（JRE）：请在服务器安装 JDK/JRE 8+，或在「驱动与方案」设置 java_home。"
	case strings.Contains(msg, "1235") || strings.Contains(msg, "tenant") || strings.Contains(dbType, "oceanbase") && strings.Contains(msg, "access denied"):
		return "OceanBase 连接需在用户名中携带租户（如 root@tenant 或 sys@tenant#cluster），且确认直连端口(2881)或代理端口(2883)及 compat_mode。"
	case strings.Contains(msg, "connection refused") || strings.Contains(msg, "timeout") || strings.Contains(msg, "i/o timeout"):
		return "网络或端口不可达：请检查主机地址、端口、防火墙 ACL 及数据库监听状态。"
	default:
		if channel == dbconn.ChannelAgent {
			return "当前通过 Agent (JDBC) 连接：如为自定义库或 GoldenDB，可在「驱动与方案」(#/drivers) 核对 driver_class、url_template 与元数据查询 YAML。"
		}
		return "请核对主机/端口、库名或服务名、账号密码；如使用 GoldenDB/达梦/金仓等国产库，建议尝试切换通道为 auto/agent 并检查驱动 JAR。"
	}
}
