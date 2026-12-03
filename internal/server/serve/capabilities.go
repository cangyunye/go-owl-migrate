package serve

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/cangyunye/owljdbc"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/dbconn"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor"
	"github.com/cangyunye/go-owl-migrate/internal/owlagent"
	"github.com/cangyunye/go-owl-migrate/internal/paths"
)

// handleGetCapabilities exposes deploy-time facts so the UI (and operators)
// can see which database types this deployment can actually reach:
//   - java: whether a JRE is available for the agent sidecar;
//   - agent_jar: whether owl-agent.jar is resolvable (it auto-downloads on
//     the first agent-channel open; here it is a presence probe only);
//   - types: per database type — native driver linked (or its build tag),
//     agent catalog coverage, driver class, jar globs, and driver jar presence.
//
// Pure probes: nothing is downloaded or executed here.
func (s *Server) handleGetCapabilities(w http.ResponseWriter, r *http.Request) {
	agentCfg := s.effectiveAgentConfig()
	if qDir := r.URL.Query().Get("jars_dir"); qDir != "" {
		agentCfg.JarsDir = qDir
	}

	dirs := owljdbc.JarSearchDirs(agentCfg.JarsDir)
	caps := dbconn.TypeCapabilities(agentCfg.JarsDir)

	// Enrich each capability with metadata profile provenance + supported objects.
	type enrichedCap struct {
		dbconn.TypeCapability
		ProfileName      string   `json:"profile_name,omitempty"`
		ProfileSource    string   `json:"profile_source,omitempty"`
		DisplayName      string   `json:"display_name,omitempty"`
		SupportedObjects []string `json:"supported_objects,omitempty"`
	}
	enriched := make([]enrichedCap, 0, len(caps))
	for _, c := range caps {
		ec := enrichedCap{TypeCapability: c}
		if p, err := extractor.ResolveProfile(c.Type); err == nil && p != nil {
			ec.ProfileName = p.Name
			ec.ProfileSource = p.Source
			ec.DisplayName = p.DisplayName
		}
		objSet := extractor.Capabilities(c.Type)
		for obj := range objSet {
			ec.SupportedObjects = append(ec.SupportedObjects, string(obj))
		}
		enriched = append(enriched, ec)
	}

	resp := map[string]any{
		"agent_jars_dir":   agentCfg.JarsDir,
		"default_jars_dir": paths.JarsDir(),
		"java":             javaStatus(agentCfg.JavaHome),
		"agent_jar":        agentJarStatus(dirs, agentCfg.AgentJar),
		"types":            enriched,
	}
	writeJSON(w, http.StatusOK, resp)
}

func javaStatus(javaHome string) map[string]any {
	candidates := []string{"java"}
	if javaHome != "" {
		bin := filepath.Join(javaHome, "bin", "java")
		candidates = []string{bin, bin + ".exe"}
	}
	for _, c := range candidates {
		if p, err := exec.LookPath(c); err == nil {
			return map[string]any{"found": true, "path": p}
		}
	}
	return map[string]any{"found": false, "java_home": javaHome}
}

func agentJarStatus(dirs []string, configured string) map[string]any {
	if configured != "" {
		if _, err := os.Stat(configured); err == nil {
			return map[string]any{"found": true, "path": configured, "configured": true}
		}
		return map[string]any{"found": false, "configured": configured,
			"download_url": owlagent.AgentJarURL(), "error": "agent_jar 指向的文件不存在"}
	}
	if jar, err := owljdbc.ResolveAgentJar(dirs, ""); err == nil {
		return map[string]any{"found": true, "path": jar}
	}
	return map[string]any{"found": false, "download_url": owlagent.AgentJarURL(),
		"hint": "缺失时首次 agent 连接会自动下载（3 次重试）；离线环境可在「驱动与方案」页面上传 owl-agent.jar 或用 " + owlagent.AgentJarURLEnv + " 指向内网镜像"}
}

// globalAgent 返回当前生效的全局 agent 段（当前配置优先，缺省回退 ~/.owl/migrate/agent.yaml）。
func (s *Server) globalAgent() config.AgentConfig {
	return s.effectiveAgentConfig()
}
