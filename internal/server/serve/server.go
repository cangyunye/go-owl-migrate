package serve

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/cangyunye/go-owl-migrate/internal/ai"
	"github.com/cangyunye/go-owl-migrate/internal/buildinfo"
	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/datasource"
	"github.com/cangyunye/go-owl-migrate/internal/dscrypto"
	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
	"github.com/cangyunye/go-owl-migrate/internal/paths"
	profilestore "github.com/cangyunye/go-owl-migrate/internal/profile"
	"github.com/cangyunye/go-owl-migrate/internal/service"
)

type Config struct {
	Store      *service.JobStore
	MasterURL  string
	ConfigPath string
	TempDir    string
	ConfigDir  string
	// AISessionsDir is where the optional AI session database lives
	// (~/.owl/migrate/ai/sessions). Empty defaults to paths.AISessionsDir.
	AISessionsDir string

	// DataSourcesDir is where reusable data-source profiles live
	// (~/.owl/migrate/datasources). Empty defaults to paths.DataSourcesDir.
	DataSourcesDir string
	Token          string
	// BindHost is the interface the serve command binds ("" = all). When it is
	// a loopback address the API additionally checks the Host header, which is
	// what makes DNS-rebinding attacks against the default unauthenticated
	// loopback server fail.
	BindHost string
}

type Server struct {
	store          *service.JobStore
	masterURL      string
	configPath     string
	tempDir        string
	configDir      string
	dataSourcesDir string
	aiSessionsDir  string
	token          string

	// openDB opens a database connection; nil means service.OpenDB. The row
	// count endpoint (rowcount.go) uses it as a test seam.
	openDB func(config.DBConfig) (*sql.DB, error)

	mu          sync.RWMutex
	cfg         *config.Config
	schemaModel *md.SchemaModel
	// schemaSource fingerprints the config the loaded schemaModel came from:
	// when the active config points at a different source, the model is
	// reported as stale rather than served as if it were the new one's.
	schemaSource metadataFingerprint

	dsOnce sync.Once
	dsErr  error
	ds     *datasource.Store

	vaultOnce sync.Once
	vaultErr  error
	vault     *dscrypto.Vault

	aiOnce  sync.Once
	aiErr   error
	aiStore *ai.SessionStore

	// loopbackOnly records that the serve command bound a loopback interface;
	// the Host guard is active only in that mode (see hostGuard).
	loopbackOnly bool

	// aiKeyCache memoizes the decrypted vault key (non-nil = loaded; the
	// pointed value may be "" for no key). aiVaultKey is on the hot path of
	// every /ai/* request — re-reading and AES-decrypting api_key.json per
	// request is pure waste. Invalidated by the /ai/key write endpoints.
	aiKeyMu    sync.Mutex
	aiKeyCache *string
}

// aiSessions lazily opens the AI conversation-session store. The AI layer is
// optional: servers that never receive /ai/plan calls never create the file.
func (s *Server) aiSessions() (*ai.SessionStore, error) {
	s.aiOnce.Do(func() {
		dir := s.aiSessionsDir
		if dir == "" {
			dir = paths.AISessionsDir()
		}
		store, err := ai.OpenSessions(dir)
		if err != nil {
			s.aiErr = err
			return
		}
		s.aiStore = store
	})
	return s.aiStore, s.aiErr
}

func NewServer(cfg Config) *Server {
	// Sync persistent user metadata/JDBC profiles (~/.owl/migrate/profiles/*.yaml)
	// before loading the active config so custom DB types are registered immediately.
	_ = profilestore.SyncGlobal()

	s := &Server{
		store:          cfg.Store,
		masterURL:      cfg.MasterURL,
		configPath:     cfg.ConfigPath,
		tempDir:        cfg.TempDir,
		configDir:      cfg.ConfigDir,
		dataSourcesDir: cfg.DataSourcesDir,
		aiSessionsDir:  cfg.AISessionsDir,
		token:          cfg.Token,
		loopbackOnly:   isLoopbackBindHost(cfg.BindHost),
		cfg:            &config.Config{},
	}
	// Restore the last active config so it survives a server restart.
	if cfg.ConfigPath != "" {
		if data, err := os.ReadFile(cfg.ConfigPath); err == nil {
			var loaded config.Config
			if yaml.Unmarshal(data, &loaded) == nil {
				loaded.ApplyDefaults() // 全局 agent 段折叠到单连接，重启后任务仍能解析 jar
				s.cfg = &loaded
			}
		}
	}
	// Enforce generation retention at startup so stale dirs don't linger
	// after long uptimes or config changes. Guarded: some tests construct
	// the server without a store.
	if s.store != nil {
		s.pruneAllGenerations()
	}
	return s
}

// configVault holds the lazy vault used to encrypt session config artifacts
// (see ai_sessions.go).
// vaultOnce / vault / vaultErr live on Server; initialized in configVault().

// dsStore lazily builds the encrypted data-source store. The key file is only
// created on first use so servers that never touch data sources stay hermetic.
func (s *Server) dsStore() (*datasource.Store, error) {
	s.dsOnce.Do(func() {
		dir := s.dataSourcesDir
		if dir == "" {
			dir = paths.DataSourcesDir()
		}
		vault, err := dscrypto.New(filepath.Dir(dir))
		if err != nil {
			s.dsErr = err
			return
		}
		s.ds = datasource.Open(dir, vault)
	})
	return s.ds, s.dsErr
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("GET /api/v1/version", s.handleVersion)
	mux.HandleFunc("GET /api/v1/jobs", s.handleListJobs)
	mux.HandleFunc("GET /api/v1/jobs/{id}", s.handleGetJob)
	mux.HandleFunc("GET /api/v1/jobs/{id}/events", s.handleGetJobEvents)
	mux.HandleFunc("GET /api/v1/jobs/{id}/checkpoints", s.handleGetJobCheckpoints)
	mux.HandleFunc("GET /api/v1/jobs/{id}/output", s.handleJobOutput)
	mux.HandleFunc("GET /api/v1/jobs/{id}/files", s.handleJobExportFiles)
	mux.HandleFunc("GET /api/v1/jobs/{id}/files/download", s.handleJobExportFileDownload)
	mux.HandleFunc("GET /api/v1/jobs/{id}/artifacts/download", s.handleJobArtifactsDownload)
	mux.HandleFunc("GET /api/v1/jobs/{id}/output/download", s.handleJobOutputDownload)
	mux.HandleFunc("GET /api/v1/artifacts", s.handleListArtifacts)
	mux.HandleFunc("GET /api/v1/artifacts/download", s.handleStandaloneArtifactDownload)
	mux.HandleFunc("GET /api/v1/dialects", s.handleGetDialects)
	mux.HandleFunc("GET /api/v1/capabilities", s.handleGetCapabilities)
	mux.HandleFunc("GET /api/v1/agent/settings", s.handleGetAgentSettings)
	mux.HandleFunc("PUT /api/v1/agent/settings", s.handlePutAgentSettings)
	mux.HandleFunc("POST /api/v1/agent/ensure-jar", s.handleEnsureAgentJar)
	mux.HandleFunc("GET /api/v1/agent/jars", s.handleListAgentJars)
	mux.HandleFunc("POST /api/v1/agent/jars", s.handleUploadAgentJar)
	mux.HandleFunc("DELETE /api/v1/agent/jars/{filename}", s.handleDeleteAgentJar)
	mux.HandleFunc("GET /api/v1/profiles", s.handleListProfiles)
	mux.HandleFunc("GET /api/v1/profiles/ir-schema", s.handleGetProfileIRSchema)
	mux.HandleFunc("GET /api/v1/profiles/{name}", s.handleGetProfile)
	mux.HandleFunc("PUT /api/v1/profiles/{name}", s.handlePutProfile)
	mux.HandleFunc("DELETE /api/v1/profiles/{name}", s.handleDeleteProfile)
	mux.HandleFunc("POST /api/v1/profiles/{name}/dry-run", s.handleDryRunProfile)
	mux.HandleFunc("GET /api/v1/ai/status", s.handleAIStatus)
	mux.HandleFunc("GET /api/v1/ai/provider", s.handleAIProvider)
	mux.HandleFunc("PUT /api/v1/ai/provider", s.handleAIUpdateProvider)
	mux.HandleFunc("POST /api/v1/ai/key", s.handleAISaveKey)
	mux.HandleFunc("DELETE /api/v1/ai/key", s.handleAIDeleteKey)
	mux.HandleFunc("POST /api/v1/ai/models", s.handleAIModels)
	mux.HandleFunc("POST /api/v1/ai/test", s.handleAITest)
	mux.HandleFunc("POST /api/v1/ai/route", s.handleAIRoute)
	mux.HandleFunc("POST /api/v1/ai/plan", s.handleAIPlan)
	mux.HandleFunc("POST /api/v1/ai/plan/confirm", s.handleAIPlanConfirm)
	mux.HandleFunc("GET /api/v1/ai/sessions", s.handleListAISessions)
	mux.HandleFunc("POST /api/v1/ai/sessions/batch-delete", s.handleBatchDeleteAISessions)
	mux.HandleFunc("GET /api/v1/ai/session/{id}", s.handleGetAISession)
	mux.HandleFunc("DELETE /api/v1/ai/session/{id}", s.handleDeleteAISession)
	mux.HandleFunc("POST /api/v1/ai/session/{id}/clone", s.handleCloneAISession)
	mux.HandleFunc("POST /api/v1/ai/session/{id}/apply", s.handleApplyAISession)
	mux.HandleFunc("POST /api/v1/conn/test", s.handleTestConn)
	mux.HandleFunc("GET /api/v1/config", s.handleGetConfig)
	mux.HandleFunc("GET /api/v1/config/current", s.handleGetCurrentConfig)
	mux.HandleFunc("PUT /api/v1/config", s.handlePutConfig)
	mux.HandleFunc("GET /api/v1/config/download", s.handleGetConfigDownload)
	mux.HandleFunc("GET /api/v1/config/status", s.handleGetConfigStatus)
	mux.HandleFunc("POST /api/v1/config/upload", s.handleUploadConfigLegacy)
	mux.HandleFunc("GET /api/v1/configs", s.handleListConfigs)
	mux.HandleFunc("POST /api/v1/configs", s.handleUploadConfig)
	mux.HandleFunc("GET /api/v1/configs/{name}", s.handleDownloadConfig)
	mux.HandleFunc("POST /api/v1/configs/{name}/load", s.handleLoadConfig)
	mux.HandleFunc("DELETE /api/v1/configs/{name}", s.handleDeleteConfig)
	mux.HandleFunc("POST /api/v1/metadata/load", s.handleMetadataLoad)
	mux.HandleFunc("GET /api/v1/metadata/tables", s.handleMetadataTables)
	mux.HandleFunc("POST /api/v1/metadata/row-count", s.handleRowCount)
	mux.HandleFunc("GET /api/v1/jobs/{id}/ws", s.handleWebSocket)
	mux.HandleFunc("POST /api/v1/migrate", s.handleStartMigrate)
	mux.HandleFunc("POST /api/v1/migrate/preflight", s.handleMigratePreflight)
	mux.HandleFunc("POST /api/v1/export", s.handleStartExport)
	mux.HandleFunc("POST /api/v1/import", s.handleStartImport)
	mux.HandleFunc("POST /api/v1/diff", s.handleDiffStart)
	mux.HandleFunc("POST /api/v1/diff-sync", s.handleDiffSyncStart)
	mux.HandleFunc("GET /api/v1/diff/{job}", s.handleDiffReport)
	mux.HandleFunc("GET /api/v1/diff/{job}/table", s.handleDiffTable)
	mux.HandleFunc("GET /api/v1/diff/{job}/rows", s.handleDiffRows)
	mux.HandleFunc("GET /api/v1/diff/{job}/sync/history", s.handleDiffSyncHistory)
	mux.HandleFunc("POST /api/v1/diff/{job}/sync/preview", s.handleDiffSyncPreview)
	mux.HandleFunc("GET /api/v1/diff/{job}/report/download", s.handleDiffReportDownload)
	mux.HandleFunc("DELETE /api/v1/jobs/{id}", s.handleCancelJob)
	mux.HandleFunc("GET /api/v1/scenarios", s.handleListScenarios)
	mux.HandleFunc("GET /api/v1/scenarios/{name}", s.handleGetScenario)
	mux.HandleFunc("POST /api/v1/scenarios/{name}/build", s.handleBuildScenarioConfig)
	mux.HandleFunc("GET /api/v1/datasources", s.handleListDataSources)
	mux.HandleFunc("GET /api/v1/datasources/{name}", s.handleGetDataSource)
	mux.HandleFunc("POST /api/v1/datasources", s.handleCreateDataSource)
	mux.HandleFunc("PUT /api/v1/datasources/{name}", s.handleUpdateDataSource)
	mux.HandleFunc("DELETE /api/v1/datasources/{name}", s.handleDeleteDataSource)
	mux.HandleFunc("POST /api/v1/datasources/{name}/pick", s.handlePickDataSource)
	mux.HandleFunc("POST /api/v1/ddl/generate", s.handleGenerateDDL)
	mux.HandleFunc("GET /api/v1/ddl/download", s.handleDownloadGen("ddl"))
	mux.HandleFunc("POST /api/v1/select/generate", s.handleGenerateSelect)
	mux.HandleFunc("GET /api/v1/select/download", s.handleDownloadGen("select"))
	mux.HandleFunc("POST /api/v1/insert/generate", s.handleGenerateInsert)
	mux.HandleFunc("GET /api/v1/insert/tables", s.handleListInsertTables)
	mux.HandleFunc("GET /api/v1/insert/download", s.handleDownloadGen("insert"))
	mux.HandleFunc("GET /api/v1/metadata/validate", s.handleMetadataValidate)
	mux.HandleFunc("GET /api/v1/metadata/tables/{schema}/{table}", s.handleMetadataTableDetail)
	mux.HandleFunc("POST /api/v1/metadata/export", s.handleExportMetadata)
	mux.HandleFunc("GET /api/v1/metadata/export/download", s.handleDownloadGen("metadata"))
	mux.HandleFunc("GET /api/v1/generations", s.handleListGenerations)
	mux.HandleFunc("GET /api/v1/generations/{id}/files", s.handleGenerationFiles)
	mux.HandleFunc("POST /api/v1/export/offline", s.handleExportOffline)
	mux.HandleFunc("GET /api/v1/export/offline/download", s.handleDownloadGen("export-offline"))
	mux.HandleFunc("GET /api/v1/show-query", s.handleShowQuery)

	s.registerPages(mux)
	s.registerDocs(mux)

	var h http.Handler = mux
	// Cross-site browser writes are rejected (Sec-Fetch-Site / Origin-vs-Host
	// comparison); safe methods pass, as do non-browser requests that carry
	// neither header (the CLI, curl scripts). The SPA is same-origin by
	// construction, so normal UI usage is unaffected.
	csrf := http.NewCrossOriginProtection()
	h = csrf.Handler(h)
	if s.token != "" {
		h = withAuth(h, s.token)
	}
	if s.loopbackOnly {
		h = s.hostGuard(h)
	}
	return h
}

// isLoopbackBindHost reports whether host binds only a loopback interface
// (the serve default). Wildcard or remote binds rely on the token instead —
// users then legitimately reach the API by arbitrary host names.
func isLoopbackBindHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.Trim(h, "[]")
	switch h {
	case "", "0.0.0.0", "::":
		// Empty / wildcard binds reach the API by arbitrary host names, so the
		// Host guard cannot apply (token mode covers them instead).
		return false
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return strings.HasPrefix(h, "127.")
}

// hostGuard rejects API requests whose Host header is not a loopback name.
// Against the default unauthenticated loopback server, a DNS-rebinding page
// (attacker host resolving to 127.0.0.1) would otherwise pass the CSRF
// same-origin check — the rebinding browser believes it is on its own origin
// — while still presenting the attacker's hostname in Host.
func (s *Server) hostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/") {
			h := r.Host
			if hp, _, err := net.SplitHostPort(h); err == nil {
				h = hp
			}
			h = strings.ToLower(strings.Trim(h, "[]"))
			switch h {
			case "localhost", "127.0.0.1", "::1":
			default:
				writeError(w, http.StatusForbidden, "host header not allowed on a loopback-bound server")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// mutateConfigAtomically replaces the active config with a modified copy
// under the write lock. In-place field writes raced with the read-side
// pattern (RLock → copy pointer → unlock → read fields): the pointer is
// shared, so a reader could observe a half-updated snapshot. Copy-on-write
// makes every handed-out pointer immutable. Only value-field mutations fit;
// callers changing maps/slices must build a fresh config themselves.
func (s *Server) mutateConfigAtomically(mut func(c *config.Config)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *s.cfg
	mut(&cp)
	s.cfg = &cp
}

// wsAPIPath matches exactly the one WebSocket route that must skip the
// Authorization header check. A generic HasSuffix(p, "/ws") used to exempt
// every path ending in /ws — including GET/PUT/DELETE /api/v1/profiles/ws and
// DELETE /api/v1/ai/session/ws — which let unauthenticated clients hit those
// routes with resource name "ws".
var wsAPIPath = regexp.MustCompile(`^/api/v1/jobs/[^/]+/ws$`)

// withAuth enforces a Bearer token on every /api/v1/* route except health,
// so the admin UI cannot be hit by unauthenticated clients. Only the exact
// WebSocket route is exempt from the header check (browsers cannot set an
// Authorization header on a WebSocket handshake; it authenticates via the
// ?token= query param inside handleWebSocket). Static assets, the SPA shell,
// and docs pages are exempt (they are served for the browser that must first
// present the token).
func withAuth(next http.Handler, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		isAPI := strings.HasPrefix(p, "/api/v1/")
		isWS := r.Method == http.MethodGet && wsAPIPath.MatchString(p)
		if isAPI && !isWS && p != "/api/v1/health" {
			auth := r.Header.Get("Authorization")
			ok := subtle.ConstantTimeCompare([]byte(auth), []byte("Bearer "+token)) == 1
			// Download routes also accept the token as a ?token= query param,
			// mirroring the WebSocket handshake: the SPA's plain <a href>
			// downloads cannot set an Authorization header. GET only — a write
			// route (PUT/DELETE …/download) must never authenticate this way —
			// and the comparison is constant-time.
			if !ok && r.Method == http.MethodGet && strings.HasSuffix(p, "/download") {
				ok = subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("token")), []byte(token)) == 1
			}
			if !ok {
				writeError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleVersion reports the build identity so the UI sidebar badge mirrors the
// binary instead of a hardcoded string.
func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"version": buildinfo.Short(),
		"commit":  buildinfo.Commit,
		"date":    buildinfo.Date,
	})
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.store.ListJobs(100)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if jobs == nil {
		jobs = []service.Job{}
	}
	// The stored config holds the decrypted DSNs the worker ran with; the
	// browser only ever gets masked connection facts (ADR-0002).
	for i := range jobs {
		jobs[i].Config = ""
	}
	writeJSON(w, http.StatusOK, jobs)
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	job, err := s.store.GetJob(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	job.Config = "" // decrypted DSNs; see handleListJobs
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleGetJobEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	afterSeq := int64(0)
	if v := r.URL.Query().Get("after_seq"); v != "" {
		afterSeq, _ = strconv.ParseInt(v, 10, 64)
	}

	events, err := s.store.GetEvents(id, afterSeq)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if events == nil {
		events = []service.ProgressEvent{}
	}
	writeJSON(w, http.StatusOK, events)
}

func (s *Server) handleGetJobCheckpoints(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cps, err := s.store.GetCheckpoints(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cps == nil {
		cps = []service.JobCheckpoint{}
	}
	writeJSON(w, http.StatusOK, cps)
}

func (s *Server) handleGetDialects(w http.ResponseWriter, r *http.Request) {
	names := make([]string, 0, len(config.ValidDialects))
	for name := range config.ValidDialects {
		names = append(names, name)
	}
	sort.Strings(names)
	writeJSON(w, http.StatusOK, names)
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	m, err := configToMap(s.cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	maskConfigMap(m)
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	var raw map[string]any
	if !decodeJSON(w, r, &raw, maxBodyBytes) {
		return
	}

	cfg, err := mapToConfig(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid config: "+err.Error())
		return
	}
	cfg.ApplyDefaults()
	if err := cfg.RegisterOwlJDBCProfiles(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()

	path, err := s.persistConfig()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "save config: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "saved", "path": path})
}

func (s *Server) handleMetadataLoad(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Metadata config.MetadataConfig `json:"metadata"`
		Source   config.DBConfig       `json:"source"`
	}
	if !decodeJSON(w, r, &req, maxBodyBytes) {
		return
	}
	// An empty body means "load from the active config" — the client only has
	// masked DSNs, so it cannot echo the connection details back.
	if req.Metadata.Type == "" && req.Source.Type == "" {
		s.mu.RLock()
		cfg := s.cfg
		s.mu.RUnlock()
		if cfg != nil {
			req.Metadata = cfg.Metadata
			req.Source = cfg.Source
		}
	}
	if resolved, refSchema, refCh, refCompat, refJarsDir, err := s.resolveDSNRefFull(req.Source.DSN); err != nil {
		writeError(w, http.StatusBadRequest, "data source: "+err.Error())
		return
	} else {
		req.Source.DSN = resolved
		if req.Source.Schema == "" {
			req.Source.Schema = refSchema
		}
		if req.Source.Channel == "" {
			req.Source.Channel = refCh
		}
		if req.Source.CompatMode == "" {
			req.Source.CompatMode = refCompat
		}
		if req.Source.Agent.JarsDir == "" && refJarsDir != "" {
			req.Source.Agent.JarsDir = refJarsDir
		}
	}
	// Inherit channel and global agent settings when omitted by the form.
	s.mu.RLock()
	activeSrcCh := s.cfg.Source.Channel
	s.mu.RUnlock()
	if req.Source.Channel == "" {
		if activeSrcCh != "" {
			req.Source.Channel = activeSrcCh
		} else if req.Metadata.Type == "database" {
			req.Source.Channel = "auto"
		}
	}
	effAgent := s.effectiveAgentConfig()
	if req.Source.Agent.JarsDir == "" {
		req.Source.Agent.JarsDir = effAgent.JarsDir
	}
	if req.Source.Agent.AgentJar == "" {
		req.Source.Agent.AgentJar = effAgent.AgentJar
	}
	if req.Source.Agent.JavaHome == "" {
		req.Source.Agent.JavaHome = effAgent.JavaHome
	}
	if len(req.Source.Agent.JvmOpts) == 0 {
		req.Source.Agent.JvmOpts = effAgent.JvmOpts
	}

	cfg := &config.Config{
		Metadata: req.Metadata,
		Source:   req.Source,
		Agent:    effAgent,
	}

	sm, err := service.LoadMetadata(cfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	s.schemaModel = sm
	s.schemaSource = s.fingerprintOf(cfg)
	s.mu.Unlock()
	s.mutateConfigAtomically(func(c *config.Config) {
		c.Metadata = req.Metadata
		c.Source = req.Source
	})

	tables := sm.GetTables()
	tableSummaries := make([]map[string]any, 0, len(tables))
	for _, tbl := range tables {
		tableSummaries = append(tableSummaries, map[string]any{
			"schema":      tbl.TableSchema,
			"name":        tbl.TableName,
			"columns":     len(tbl.Columns),
			"primary_key": pkNames(tbl),
			"row_count":   tbl.RowCount,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"table_count": len(tables),
		"tables":      tableSummaries,
	})
}

func (s *Server) handleMetadataTables(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	sm := s.schemaModel
	s.mu.RUnlock()

	if sm == nil {
		writeError(w, http.StatusBadRequest, "metadata not loaded; call POST /api/v1/metadata/load first")
		return
	}

	tables := sm.GetTables()
	result := make([]map[string]any, 0, len(tables))
	for _, tbl := range tables {
		cols := make([]map[string]any, 0, len(tbl.Columns))
		for _, col := range tbl.Columns {
			cols = append(cols, map[string]any{
				"name":     col.ColumnName,
				"type":     col.DataType,
				"length":   col.DataLength,
				"nullable": col.Nullable,
				"default":  col.DefaultValue,
			})
		}
		result = append(result, map[string]any{
			"schema":      tbl.TableSchema,
			"name":        tbl.TableName,
			"columns":     cols,
			"primary_key": pkNames(tbl),
			"row_count":   tbl.RowCount,
			"comment":     tbl.TableComment,
		})
	}
	writeJSON(w, http.StatusOK, result)
}

func pkNames(tbl *md.TableDef) []string {
	pks := tbl.GetPrimaryKeys()
	names := make([]string, len(pks))
	for i, pk := range pks {
		names[i] = pk.ColumnName
	}
	return names
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

const (
	maxBodyBytes   = 1 << 20 // 1 MiB general request bodies
	maxConfigBytes = 2 << 20 // 2 MiB config YAML uploads
)

// decodeJSON enforces the body limit then decodes JSON, writing a 400 error
// and returning false on failure. The body is read in full under
// MaxBytesReader first so an oversized body is reported as too large even
// when it is also malformed JSON.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusBadRequest, "request body too large")
		} else {
			writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		}
		return false
	}
	if err := json.Unmarshal(data, v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

// maskConfigMap masks DSN passwords in a serialized config map before it is
// returned by read endpoints.
func maskConfigMap(m map[string]any) {
	for _, key := range []string{"source", "target"} {
		sec, _ := m[key].(map[string]any)
		if sec == nil {
			continue
		}
		if dsn, ok := sec["dsn"].(string); ok && dsn != "" {
			sec["dsn"] = config.MaskDSN(dsn)
		}
	}
}

func configToMap(cfg *config.Config) (map[string]any, error) {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func mapToConfig(m map[string]any) (*config.Config, error) {
	data, err := yaml.Marshal(m)
	if err != nil {
		return nil, err
	}
	var cfg config.Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}
