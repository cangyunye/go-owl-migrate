package serve

import (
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
	if cfgAgent.JarsDir == "" {
		cfgAgent.JarsDir = saved.JarsDir
	}
	if cfgAgent.AgentJar == "" {
		cfgAgent.AgentJar = saved.AgentJar
	}
	if cfgAgent.JavaHome == "" {
		cfgAgent.JavaHome = saved.JavaHome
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
	saved, _ := profilestore.LoadAgentSettings()
	eff := s.effectiveAgentConfig()
	dirs := owljdbc.JarSearchDirs(eff.JarsDir)
	writeJSON(w, http.StatusOK, map[string]any{
		"jars_dir":           eff.JarsDir,
		"agent_jar":          eff.AgentJar,
		"java_home":          eff.JavaHome,
		"saved":              saved,
		"default_jars_dir":   paths.JarsDir(),
		"search_dirs":        dirs,
		"java":               javaStatus(eff.JavaHome),
		"agent_jar_status":   agentJarStatus(dirs, eff.AgentJar),
		"agent_jar_url":      owlagent.AgentJarURL(),
		"agent_jar_url_env":  owlagent.AgentJarURLEnv,
	})
}

func (s *Server) handlePutAgentSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JarsDir  string `json:"jars_dir"`
		AgentJar string `json:"agent_jar"`
		JavaHome string `json:"java_home"`
	}
	if !decodeJSON(w, r, &req, maxBodyBytes) {
		return
	}
	next := config.AgentConfig{
		JarsDir:  strings.TrimSpace(req.JarsDir),
		AgentJar: strings.TrimSpace(req.AgentJar),
		JavaHome: strings.TrimSpace(req.JavaHome),
	}
	if err := profilestore.SaveAgentSettings(next); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Mirror into active in-memory config so subsequent test/job calls see it immediately.
	s.mu.Lock()
	s.cfg.Agent = next
	s.cfg.Source.Agent = next
	s.cfg.Target.Agent = next
	s.mu.Unlock()

	s.handleGetAgentSettings(w, r)
}

func (s *Server) handleEnsureAgentJar(w http.ResponseWriter, r *http.Request) {
	eff := s.effectiveAgentConfig()
	targetDir := eff.JarsDir
	if targetDir == "" {
		targetDir = paths.JarsDir()
		_ = os.MkdirAll(targetDir, 0755)
		// Persist jars_dir so owl-agent.jar stays discoverable by jobs/workers.
		eff.JarsDir = targetDir
		_ = profilestore.SaveAgentSettings(eff)
		s.mu.Lock()
		if s.cfg.Agent.JarsDir == "" {
			s.cfg.Agent.JarsDir = targetDir
			s.cfg.Source.Agent.JarsDir = targetDir
			s.cfg.Target.Agent.JarsDir = targetDir
		}
		s.mu.Unlock()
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
	managedDir := profilestore.EffectiveJarsDir(eff.JarsDir)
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

	tmp := dest + ".part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "写入临时文件失败: "+err.Error())
		return
	}
	written := int64(0)
	if _, err := out.Write(magic[:]); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	written += 2
	n, err := io.Copy(out, io.LimitReader(file, maxJarUploadBytes))
	if err != nil {
		out.Close()
		_ = os.Remove(tmp)
		writeError(w, http.StatusInternalServerError, "保存文件失败: "+err.Error())
		return
	}
	written += n
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		writeError(w, http.StatusInternalServerError, "提交 JAR 文件失败: "+err.Error())
		return
	}

	// Ensure persistent agent.yaml points jars_dir at targetDir when previously unset,
	// so both Web tests and worker subprocesses pick up the uploaded JAR immediately.
	if eff.JarsDir == "" {
		eff.JarsDir = targetDir
		_ = profilestore.SaveAgentSettings(eff)
		s.mu.Lock()
		if s.cfg.Agent.JarsDir == "" {
			s.cfg.Agent.JarsDir = targetDir
			s.cfg.Source.Agent.JarsDir = targetDir
			s.cfg.Target.Agent.JarsDir = targetDir
		}
		s.mu.Unlock()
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
