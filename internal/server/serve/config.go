package serve

import (
	"net/http"
	"os"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/paths"
	"github.com/cangyunye/go-owl-migrate/internal/service"
)

// maskDSNValues returns a copy of form values with the full-DSN entries
// masked. Read endpoints must never hand the browser a decryptable DSN
// (ADR-0002: the browser only ever holds masked connection facts).
func maskDSNValues(values map[string]string) map[string]string {
	out := make(map[string]string, len(values))
	for k, v := range values {
		if k == "source_dsn" || k == "target_dsn" {
			v = config.MaskDSN(v)
		}
		out[k] = v
	}
	return out
}

// maskConfigYAML masks passwords embedded in dsn values (any recognized DSN
// grammar) across a YAML document, leaving non-DSN lines untouched.
func maskConfigYAML(doc string) string {
	if !strings.Contains(doc, "dsn") {
		return doc
	}
	lines := strings.Split(doc, "\n")
	for i, ln := range lines {
		if m := dsnKeyLine.FindStringSubmatchIndex(ln); m != nil {
			lines[i] = ln[:m[1]] + config.ReplaceDSNPassword(ln[m[1]:], "******")
		}
	}
	return strings.Join(lines, "\n")
}

// maskConfigMapDSNs masks the source/target dsn entries of a config rendered
// as a generic map (the shape returned by configToMap).
func maskConfigMapDSNs(m map[string]any) {
	for _, sec := range []string{"source", "target"} {
		s, _ := m[sec].(map[string]any)
		if s == nil {
			continue
		}
		if d, _ := s["dsn"].(string); d != "" {
			s["dsn"] = config.MaskDSN(d)
		}
	}
}

// writeTempConfigYAML writes YAML that may embed plaintext credentials to the
// owl-private temp dir (~/.owl/migrate/temp) for config.Load round-trips —
// never the shared system tmp, where a crash would leave the secrets readable
// by other local users. Caller removes the returned path (defer it).
func writeTempConfigYAML(yamlText string) (string, error) {
	dir := paths.TempDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, "owl-cfg-*.yaml")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	if _, err := tmp.WriteString(yamlText); err != nil {
		tmp.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	_ = os.Chmod(name, 0600)
	return name, nil
}

// isMaskedDSN reports whether v carries the display mask. Values echoed back
// from masked read endpoints must never be persisted as connection facts —
// build endpoints resolve them back to the stored DSN instead.
func isMaskedDSN(v string) bool {
	return strings.Contains(v, "******")
}

// persistConfig writes the current config to disk as YAML so it can be used
// with the CLI. It is a no-op (without error) if no config path is set. The
// file holds decrypted DSNs (data-source references are resolved server-side),
// so it is written owner-only.
func (s *Server) persistConfig() (string, error) {
	s.mu.RLock()
	cfg := s.cfg
	path := s.configPath
	s.mu.RUnlock()

	if path == "" {
		return "", nil
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return "", err
	}
	header := "# Saved from owl-migrate web UI\n"
	if err := os.WriteFile(path, append([]byte(header), data...), 0600); err != nil {
		return "", err
	}
	return path, nil
}

// handleGetCurrentConfig returns the active config in the shape the scenario
// form consumes: detected scenario + reverse-mapped form values + YAML. DSNs
// are masked: a saved data-source reference was already resolved to plaintext
// server-side, so an unmasked response would leak the stored password to the
// page (and to anything it embeds the values in).
func (s *Server) handleGetCurrentConfig(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	cfg := s.cfg
	s.mu.RUnlock()

	data, err := yaml.Marshal(cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"scenario": service.DetectScenario(cfg),
		"values":   maskDSNValues(service.ExtractFormValues(cfg)),
		"yaml":     maskConfigYAML(string(data)),
		"empty":    reflect.DeepEqual(cfg, &config.Config{}),
	})
}

func (s *Server) handleGetConfigDownload(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	cfg := s.cfg
	s.mu.RUnlock()

	data, err := yaml.Marshal(cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/x-yaml")
	w.Header().Set("Content-Disposition", `attachment; filename="migrate.yaml"`)
	w.Write(data)
}

// handleGetConfigStatus reports where the config is stored and a short summary,
// so every page can show which config is currently active.
func (s *Server) handleGetConfigStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	cfg := s.cfg
	path := s.configPath
	sm := s.schemaModel
	finger := s.schemaSource
	s.mu.RUnlock()

	metadataLoaded := sm != nil
	tableCount := 0
	if metadataLoaded {
		tableCount = len(sm.GetTables())
	}
	// Loaded tables that came from a different source (schema/DSN/type/file
	// changed since the extraction) must not pass as current.
	metadataStale := metadataLoaded && finger.staleAgainst(s.fingerprintOf(cfg))

	_, statErr := os.Stat(path)
	onDisk := path != "" && statErr == nil

	writeJSON(w, http.StatusOK, map[string]any{
		"path":            path,
		"on_disk":         onDisk,
		"target_dialect":  cfg.DDL.TargetDialect,
		"metadata_type":   cfg.Metadata.Type,
		"source_type":     cfg.Source.Type,
		"target_type":     cfg.Target.Type,
		"metadata_loaded": metadataLoaded,
		"metadata_stale":  metadataStale,
		"table_count":     tableCount,
		// Password-free endpoint identities: which machine/database/schema/user
		// each side actually points at (the browser only holds masked DSNs).
		"source": s.connIdentityOf(cfg.Source),
		"target": s.connIdentityOf(cfg.Target),
	})
}

// handleUploadConfig parses user-supplied YAML (from a file or pasted text)
// and makes it the current config, persisting it to disk.
func (s *Server) handleUploadConfigLegacy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		YAML string `json:"yaml"`
	}
	if !decodeJSON(w, r, &req, maxConfigBytes) {
		return
	}
	if req.YAML == "" {
		writeError(w, http.StatusBadRequest, "empty config content")
		return
	}

	var cfg config.Config
	if err := yaml.Unmarshal([]byte(req.YAML), &cfg); err != nil {
		writeError(w, http.StatusBadRequest, "invalid YAML: "+err.Error())
		return
	}
	// 与 config.Load 同一折叠：全局 agent 段落到 source/target 单连接配置，
	// worker 子进程经 configToMap 往返后仍能解析 jar 路径。
	cfg.ApplyDefaults()
	if err := cfg.RegisterOwlJDBCProfiles(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	s.cfg = &cfg
	path := s.configPath
	s.mu.Unlock()

	// Persist the uploaded YAML verbatim so the file on disk matches what the
	// user uploaded (rather than a re-marshaled/normalized copy). The file may
	// embed plaintext passwords; keep it owner-only.
	if path != "" {
		if err := os.WriteFile(path, []byte(req.YAML), 0600); err != nil {
			writeError(w, http.StatusInternalServerError, "save config: "+err.Error())
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "uploaded",
		"path":     path,
		"scenario": service.DetectScenario(&cfg),
		"values":   maskDSNValues(service.ExtractFormValues(&cfg)),
		"yaml":     req.YAML,
	})
}
