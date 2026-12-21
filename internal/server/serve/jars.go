package serve

import (
	"archive/zip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/cangyunye/owljdbc"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/dbconn"
	"github.com/cangyunye/go-owl-migrate/internal/owlagent"
	"github.com/cangyunye/go-owl-migrate/internal/paths"
	profilestore "github.com/cangyunye/go-owl-migrate/internal/profile"
)

const maxJarUploadBytes = 128 << 20 // 128 MiB

type jarFileInfo struct {
	Name         string   `json:"name"`
	Path         string   `json:"path"`
	Size         int64    `json:"size"`
	ModTime      string   `json:"mod_time"`
	IsAgentJar   bool     `json:"is_agent_jar,omitempty"`
	MatchedTypes []string `json:"matched_types,omitempty"`
	Deletable    bool     `json:"deletable"`
}

func (s *Server) effectiveAgentConfig() config.AgentConfig {
	s.mu.RLock()
	cfgAgent := s.cfg.Agent
	s.mu.RUnlock()

	saved, _ := profilestore.LoadAgentSettings()
	return s.effectiveAgentConfigWith(cfgAgent, saved)
}

// effectiveAgentConfigWith merges the in-config and persisted agent settings
// (plus the default jars dir). Handlers that need both `saved` and `eff` use
// this directly with a single LoadAgentSettings read instead of the two the
// old effectiveAgentConfig + LoadAgentSettings pair cost per request.
func (s *Server) effectiveAgentConfigWith(cfgAgent, saved config.AgentConfig) config.AgentConfig {
	if cfgAgent.JarsDir == "" {
		cfgAgent.JarsDir = saved.JarsDir
	}
	if cfgAgent.AgentJar == "" {
		cfgAgent.AgentJar = saved.AgentJar
	}
	if cfgAgent.JavaHome == "" {
		cfgAgent.JavaHome = saved.JavaHome
	}
	if len(cfgAgent.JvmOpts) == 0 {
		cfgAgent.JvmOpts = saved.JvmOpts
	}
	if cfgAgent.JarsDir == "" {
		// If ~/.owl/migrate/jars already exists, use it automatically so uploaded
		// JARs are found even before a user explicitly configures jars_dir.
		if st, err := os.Stat(paths.JarsDir()); err == nil && st.IsDir() {
			cfgAgent.JarsDir = paths.JarsDir()
		}
	}
	return cfgAgent
}

func (s *Server) handleGetAgentSettings(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	cfgAgent := s.cfg.Agent
	s.mu.RUnlock()
	saved, _ := profilestore.LoadAgentSettings()
	eff := s.effectiveAgentConfigWith(cfgAgent, saved)
	dirs := owljdbc.JarSearchDirs(eff.JarsDir)
	writeJSON(w, http.StatusOK, map[string]any{
		"jars_dir":          eff.JarsDir,
		"agent_jar":         eff.AgentJar,
		"java_home":         eff.JavaHome,
		"jvm_opts":          eff.JvmOpts,
		"saved":             saved,
		"default_jars_dir":  paths.JarsDir(),
		"search_dirs":       dirs,
		"java":              javaStatus(eff.JavaHome),
		"agent_jar_status":  agentJarStatus(dirs, eff.AgentJar),
		"agent_jar_url":     owlagent.AgentJarURL(),
		"agent_jar_url_env": owlagent.AgentJarURLEnv,
	})
}

// webJarsDirOK reports whether dir may be used as the target of Web-side JAR
// management (upload / delete / ensure-jar / settings). jars_dir is
// client-settable via PUT /agent/settings, so without this guard a client
// could retarget uploads, deletes and the agent-jar download at arbitrary host
// paths. The Web surface is restricted to the managed jars dir; custom
// locations (intranet mirrors, NAS shares) stay available via the agent.yaml
// config file for offline setups — the Web UI just won't write there.
func webJarsDirOK(dir string) bool {
	managedAbs, err := filepath.Abs(paths.JarsDir())
	if err != nil {
		return false
	}
	targetAbs, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(managedAbs, targetAbs)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

// webAgentJarOK reports whether a configured agent_jar path may be used by the
// Web-managed channel: it must live inside the managed jars dir, because it is
// later handed to `java -jar` — a client-settable unrestricted path would let
// the service execute whichever file the client points at.
func webAgentJarOK(agentJar string) bool {
	if strings.TrimSpace(agentJar) == "" {
		return true
	}
	return webJarsDirOK(filepath.Dir(agentJar))
}

func (s *Server) handlePutAgentSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JarsDir  string   `json:"jars_dir"`
		AgentJar string   `json:"agent_jar"`
		JavaHome string   `json:"java_home"`
		JvmOpts  []string `json:"jvm_opts"`
	}
	if !decodeJSON(w, r, &req, maxBodyBytes) {
		return
	}
	opts, err := config.ValidateJvmOpts(req.JvmOpts)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	next := config.AgentConfig{
		JarsDir:  strings.TrimSpace(req.JarsDir),
		AgentJar: strings.TrimSpace(req.AgentJar),
		JavaHome: strings.TrimSpace(req.JavaHome),
		JvmOpts:  opts,
	}
	if next.JarsDir != "" && !webJarsDirOK(next.JarsDir) {
		writeError(w, http.StatusForbidden,
			"出于安全考虑，Web 界面只能管理默认驱动目录 "+paths.JarsDir()+
				"；自定义目录请直接编辑 ~/.owl/migrate/agent.yaml")
		return
	}
	if !webAgentJarOK(next.AgentJar) {
		writeError(w, http.StatusForbidden,
			"出于安全考虑，Web 界面只能引用默认驱动目录内的 owl-agent.jar；自定义路径请直接编辑 ~/.owl/migrate/agent.yaml")
		return
	}
	if err := profilestore.SaveAgentSettings(next); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Mirror into active in-memory config so subsequent test/job calls see it
	// immediately. Copy-on-write: readers hold the old pointer and never see a
	// half-updated struct.
	s.mutateConfigAtomically(func(c *config.Config) {
		c.Agent = next
		c.Source.Agent = next
		c.Target.Agent = next
	})

	s.handleGetAgentSettings(w, r)
}

func (s *Server) handleEnsureAgentJar(w http.ResponseWriter, r *http.Request) {
	eff := s.effectiveAgentConfig()
	targetDir := eff.JarsDir
	if targetDir != "" && !webJarsDirOK(targetDir) {
		writeError(w, http.StatusForbidden,
			"jars_dir 指向自定义目录（"+targetDir+"），Web 端不执行自动下载；如需自动下载请清空 jars_dir 或改回默认目录")
		return
	}
	if !webAgentJarOK(eff.AgentJar) {
		writeError(w, http.StatusForbidden, "agent_jar 指向受管目录之外，Web 端不执行自动下载")
		return
	}
	if targetDir == "" {
		targetDir = paths.JarsDir()
		_ = os.MkdirAll(targetDir, 0755)
		// Persist jars_dir so owl-agent.jar stays discoverable by jobs/workers.
		eff.JarsDir = targetDir
		_ = profilestore.SaveAgentSettings(eff)
		s.mutateConfigAtomically(func(c *config.Config) {
			if c.Agent.JarsDir == "" {
				c.Agent.JarsDir = targetDir
				c.Source.Agent.JarsDir = targetDir
				c.Target.Agent.JarsDir = targetDir
			}
		})
	}
	dirs := owljdbc.JarSearchDirs(targetDir)
	jarPath, err := owlagent.EnsureAgentJar(dirs, eff.AgentJar)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           false,
			"error":        err.Error(),
			"download_url": owlagent.AgentJarURL(),
			"target_dir":   targetDir,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"path": jarPath,
	})
}

func (s *Server) handleListAgentJars(w http.ResponseWriter, r *http.Request) {
	eff := s.effectiveAgentConfig()
	// eff.JarsDir is already the merged (config > agent.yaml > default) value,
	// so resolve the managed dir inline instead of EffectiveJarsDir, which
	// would re-read agent.yaml when it is empty.
	managedDir := strings.TrimSpace(eff.JarsDir)
	if managedDir == "" {
		managedDir = paths.JarsDir()
	}
	managedAbs, _ := filepath.Abs(managedDir)

	dirs := owljdbc.JarSearchDirs(eff.JarsDir)
	// Also inspect managedDir if not yet in dirs.
	hasManaged := false
	for _, d := range dirs {
		if a, _ := filepath.Abs(d); a == managedAbs {
			hasManaged = true
			break
		}
	}
	if !hasManaged {
		dirs = append([]string{managedDir}, dirs...)
	}

	// Build matcher map from owljdbc profiles so we can show which DB types each JAR serves.
	caps := dbconn.TypeCapabilities(eff.JarsDir)
	seenPaths := map[string]bool{}
	var jars []jarFileInfo

	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		dirAbs, _ := filepath.Abs(dir)
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".jar") {
				continue
			}
			full := filepath.Join(dirAbs, e.Name())
			if seenPaths[full] {
				continue
			}
			seenPaths[full] = true
			info, err := e.Info()
			if err != nil {
				continue
			}
			isAgent, _ := filepath.Match("owl-agent*.jar", e.Name())
			var matched []string
			for _, c := range caps {
				for _, g := range c.JarGlobs {
					if ok, _ := filepath.Match(g, e.Name()); ok {
						matched = append(matched, c.Type)
						break
					}
				}
			}
			sort.Strings(matched)
			jars = append(jars, jarFileInfo{
				Name:         e.Name(),
				Path:         full,
				Size:         info.Size(),
				ModTime:      info.ModTime().Format(time.RFC3339),
				IsAgentJar:   isAgent,
				MatchedTypes: matched,
				Deletable:    dirAbs == managedAbs,
			})
		}
	}
	sort.Slice(jars, func(i, j int) bool { return jars[i].Name < jars[j].Name })

	writeJSON(w, http.StatusOK, map[string]any{
		"jars_dir": managedDir,
		"jars":     jars,
	})
}

func (s *Server) handleUploadAgentJar(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxJarUploadBytes+1<<20)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "解析上传文件失败: "+err.Error())
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "请上传名为 file 的 .jar 文件")
		return
	}
	defer file.Close()

	base := filepath.Base(strings.TrimSpace(header.Filename))
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, `/\`) {
		writeError(w, http.StatusBadRequest, "非法文件名")
		return
	}
	if !strings.HasSuffix(strings.ToLower(base), ".jar") {
		writeError(w, http.StatusBadRequest, "仅允许上传 .jar 文件")
		return
	}

	// Verify ZIP/JAR magic header ('P', 'K').
	var magic [2]byte
	if _, err := io.ReadFull(file, magic[:]); err != nil {
		writeError(w, http.StatusBadRequest, "文件为空或读取失败")
		return
	}
	if magic[0] != 'P' || magic[1] != 'K' {
		writeError(w, http.StatusBadRequest, "文件内容不是合法的 JAR/ZIP 归档（缺少 PK 文件头）")
		return
	}

	eff := s.effectiveAgentConfig()
	targetDir := profilestore.EffectiveJarsDir(eff.JarsDir)
	if !webJarsDirOK(targetDir) {
		writeError(w, http.StatusForbidden,
			"出于安全考虑，Web 界面只能上传到默认驱动目录 "+paths.JarsDir()+
				"；当前 jars_dir 为自定义目录，请直接放置文件或改回默认目录")
		return
	}
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		writeError(w, http.StatusInternalServerError, "创建 jars 目录失败: "+err.Error())
		return
	}

	dirAbs, err := filepath.Abs(targetDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	dest := filepath.Join(dirAbs, base)
	if !strings.HasPrefix(dest, dirAbs+string(os.PathSeparator)) {
		writeError(w, http.StatusBadRequest, "非法目标路径")
		return
	}

	// Unique temp name: the fixed "<dest>.part" broke under concurrent uploads
	// of the same file name (interleaved writes, spurious ENOENT on rename)
	// and followed a planted symlink.
	tmp, err := os.CreateTemp(dirAbs, ".jar-*"+".part")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "写入临时文件失败: "+err.Error())
		return
	}
	tmpName := tmp.Name()
	cleanupTmp := func() { tmp.Close(); _ = os.Remove(tmpName) }

	written := int64(0)
	if _, err := tmp.Write(magic[:]); err != nil {
		cleanupTmp()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	written += 2
	// Copy one byte beyond the limit so an oversized upload is detected as a
	// truncated write instead of silently committing a broken JAR.
	n, err := io.Copy(tmp, io.LimitReader(file, maxJarUploadBytes-2+1))
	if err != nil {
		cleanupTmp()
		writeError(w, http.StatusInternalServerError, "保存文件失败: "+err.Error())
		return
	}
	if written+n > maxJarUploadBytes {
		cleanupTmp()
		writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("文件超过大小上限 %d MiB", maxJarUploadBytes>>20))
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Validate the archive structure before committing: the 2-byte magic only
	// proves "some ZIP-ish content"; a truncated or corrupt JAR would sit in
	// the driver dir until an agent launch fails cryptically.
	zr, err := zip.OpenReader(tmpName)
	if err != nil {
		_ = os.Remove(tmpName)
		writeError(w, http.StatusBadRequest, "文件不是合法的 JAR/ZIP 归档: "+err.Error())
		return
	}
	// Windows cannot rename a file that is still open; Close before commit.
	if err := zr.Close(); err != nil {
		_ = os.Remove(tmpName)
		writeError(w, http.StatusInternalServerError, "关闭 JAR 归档失败: "+err.Error())
		return
	}
	if err := os.Rename(tmpName, dest); err != nil {
		_ = os.Remove(tmpName)
		writeError(w, http.StatusInternalServerError, "提交 JAR 文件失败: "+err.Error())
		return
	}

	// Ensure persistent agent.yaml points jars_dir at targetDir when previously unset,
	// so both Web tests and worker subprocesses pick up the uploaded JAR immediately.
	if eff.JarsDir == "" {
		eff.JarsDir = targetDir
		_ = profilestore.SaveAgentSettings(eff)
		s.mutateConfigAtomically(func(c *config.Config) {
			if c.Agent.JarsDir == "" {
				c.Agent.JarsDir = targetDir
				c.Source.Agent.JarsDir = targetDir
				c.Target.Agent.JarsDir = targetDir
			}
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"name":     base,
		"path":     dest,
		"size":     written,
		"jars_dir": targetDir,
		"message":  fmt.Sprintf("已上传 %s (%d bytes) 到 %s", base, written, targetDir),
	})
}

func (s *Server) handleDeleteAgentJar(w http.ResponseWriter, r *http.Request) {
	filename := strings.TrimSpace(r.PathValue("filename"))
	base := filepath.Base(filename)
	if base == "" || base != filename || !strings.HasSuffix(strings.ToLower(base), ".jar") || strings.ContainsAny(base, `/\`) {
		writeError(w, http.StatusBadRequest, "非法 JAR 文件名")
		return
	}
	eff := s.effectiveAgentConfig()
	targetDir := profilestore.EffectiveJarsDir(eff.JarsDir)
	if !webJarsDirOK(targetDir) {
		writeError(w, http.StatusForbidden,
			"出于安全考虑，Web 界面只能删除默认驱动目录中的 JAR；当前 jars_dir 为自定义目录")
		return
	}
	dirAbs, err := filepath.Abs(targetDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	dest := filepath.Join(dirAbs, base)
	if !strings.HasPrefix(dest, dirAbs+string(os.PathSeparator)) {
		writeError(w, http.StatusBadRequest, "非法路径")
		return
	}
	if err := os.Remove(dest); err != nil {
		if os.IsNotExist(err) {
			writeError(w, http.StatusNotFound, "JAR 文件不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": base})
}
