package serve

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/datasource"
	"github.com/cangyunye/go-owl-migrate/internal/service"
)

func (s *Server) handleListScenarios(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"scenarios":    service.ScenarioSchemas(),
		"dsn_examples": service.DSNExamples(),
		"dsn_families": service.DSNFamilies(),
		"dsn_fields":   service.DSNComponentMeta(),
	})
}

func (s *Server) handleGetScenario(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	sc, ok := service.ScenarioSchema(name)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown scenario "+name)
		return
	}
	writeJSON(w, http.StatusOK, sc)
}

// handleBuildScenarioConfig builds a Config from submitted form values and
// returns it as both a structured map and ready-to-use YAML. When save is
// true the result also becomes the server's current config.
func (s *Server) handleBuildScenarioConfig(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	var req struct {
		Values map[string]string `json:"values"`
		Save   bool              `json:"save"`
		// Library 非空时把解析后的完整配置（数据源引用已在服务端还原，
		// 浏览器从未接触明文）额外存一份进配置库；当前配置不受影响。
		Library string `json:"library"`
	}
	if !decodeJSON(w, r, &req, maxBodyBytes) {
		return
	}

	s.mu.RLock()
	baseCfg := s.cfg
	s.mu.RUnlock()

	cfg, err := service.MergeScenarioConfig(baseCfg, name, req.Values)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Masked-echo round trip: read endpoints hand the form masked DSNs, so a
	// value the user did not edit comes back carrying the display mask. Resolve
	// it back to the stored DSN instead of persisting the literal mask.
	restoreMaskedDSNs(cfg, baseCfg, req.Values)

	// Resolve any server-side data-source references in the DSN fields. A value
	// of "datasource:<name>" is replaced with the decrypted DSN, so the stored
	// password never has to round-trip through the browser.
	resolved := s.resolveDSRefs(w, cfg, req.Values)
	if resolved == nil {
		return
	}

	if req.Save {
		s.mu.Lock()
		s.cfg = cfg
		s.mu.Unlock()
		if _, err := s.persistConfig(); err != nil {
			writeError(w, http.StatusInternalServerError, "save config: "+err.Error())
			return
		}
	}

	librarySaved := ""
	if strings.TrimSpace(req.Library) != "" {
		name := sanitizeConfigName(strings.TrimSpace(req.Library))
		if name == "" {
			name = fmt.Sprintf("config-%s", time.Now().Format("20060102-150405"))
		}
		libPath, err := s.safeConfigPath(name)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := os.MkdirAll(s.configDir, 0755); err != nil {
			writeError(w, http.StatusInternalServerError, "create config dir: "+err.Error())
			return
		}
		libYAML, err := yaml.Marshal(cfg)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		// The library copy holds the resolved (decrypted) DSN by design — it is
		// a ready-to-run config. Keep it owner-only so other local users cannot
		// read the password.
		if err := os.WriteFile(libPath, libYAML, 0600); err != nil {
			writeError(w, http.StatusInternalServerError, "save to library: "+err.Error())
			return
		}
		librarySaved = name
	}

	out, err := configToMap(cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Browser-facing response: mask every DSN password (both data-source
	// resolutions and hand-typed DSNs) so neither the preview nor a later
	// form refill ever holds the plaintext.
	maskConfigMapDSNs(out)
	yamlBytes, err := yaml.Marshal(cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"scenario":      name,
		"config":        out,
		"yaml":          maskConfigYAML(string(yamlBytes)),
		"saved":         req.Save,
		"library_saved": librarySaved,
		"path":          s.configPath,
	})
}

// restoreMaskedDSNs replaces DSN values that came back from a masked read
// endpoint (password replaced by the display mask and not edited since) with
// the config they were masked from, so saving a form that round-tripped
// through the browser never persists the literal mask. Unrecognized masked
// values (no stored counterpart) are left as-is; config validation will
// reject them rather than silently connecting with a broken DSN.
func restoreMaskedDSNs(cfg, base *config.Config, values map[string]string) {
	if base == nil {
		return
	}
	pairs := []struct {
		key     string
		cur     *string
		baseDSN string
	}{
		{"source_dsn", &cfg.Source.DSN, base.Source.DSN},
		{"target_dsn", &cfg.Target.DSN, base.Target.DSN},
	}
	for _, p := range pairs {
		submitted, ok := values[p.key]
		if !ok || !isMaskedDSN(submitted) {
			continue
		}
		if submitted == config.MaskDSN(p.baseDSN) {
			*p.cur = p.baseDSN
		}
	}
}

// resolveDSRefs substitutes "datasource:<name>" DSN values with the stored
// (decrypted) DSN. It returns the set of resolved dsn field keys, or nil after
// writing a 4xx/5xx error on failure.
func (s *Server) resolveDSRefs(w http.ResponseWriter, cfg *config.Config, values map[string]string) map[string]bool {
	store, err := s.dsStore()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "data-source store: "+err.Error())
		return nil
	}
	resolved := map[string]bool{}
	for _, field := range []struct {
		key string
		db  *config.DBConfig
	}{
		{"source_dsn", &cfg.Source},
		{"target_dsn", &cfg.Target},
	} {
		val := values[field.key]
		if !datasource.IsRef(val) {
			continue
		}
		name := datasource.RefName(val)
		rec, err := store.ResolveRecord(name)
		if err != nil {
			writeError(w, http.StatusBadRequest, "data source "+name+": "+err.Error())
			return nil
		}
		field.db.DSN = rec.DSN
		if field.db.Channel == "" && rec.Channel != "" {
			field.db.Channel = rec.Channel
		}
		if field.db.CompatMode == "" && rec.CompatMode != "" {
			field.db.CompatMode = rec.CompatMode
		}
		if field.db.Agent.JarsDir == "" && rec.AgentJarsDir != "" {
			field.db.Agent.JarsDir = rec.AgentJarsDir
		}
		resolved[field.key] = true
	}
	return resolved
}
