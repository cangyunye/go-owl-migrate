package serve

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/cangyunye/owljdbc"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/dbconn"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor/profile"
	"github.com/cangyunye/go-owl-migrate/internal/owlagent"
	"github.com/cangyunye/go-owl-migrate/internal/paths"
	profilestore "github.com/cangyunye/go-owl-migrate/internal/profile"
	"github.com/cangyunye/go-owl-migrate/internal/service"
)

type profileSummary struct {
	Name             string   `json:"name"`
	DisplayName      string   `json:"display_name"`
	Description      string   `json:"description,omitempty"`
	Extends          string   `json:"extends,omitempty"`
	Family           string   `json:"family"`
	Placeholder      string   `json:"placeholder"`
	Source           string   `json:"source"`
	SourcePath       string   `json:"source_path,omitempty"`
	BuiltinBase      bool     `json:"builtin_base"`
	HasJDBC          bool     `json:"has_jdbc"`
	DriverClass      string   `json:"driver_class,omitempty"`
	JarGlobs         []string `json:"jar_globs,omitempty"`
	SupportedObjects []string `json:"supported_objects"`
}

func (s *Server) handleListProfiles(w http.ResponseWriter, r *http.Request) {
	names := extractor.Profiles().ListNames()
	items := make([]profileSummary, 0, len(names))
	for _, name := range names {
		p, err := extractor.Profiles().Resolve(name)
		if err != nil {
			continue
		}
		raw, _ := extractor.Profiles().Raw(name)
		var objs []string
		for _, obj := range profile.ObjectOrder {
			if q := p.Queries[obj]; q != nil && !q.Disabled && strings.TrimSpace(q.SQL) != "" {
				objs = append(objs, obj)
			}
		}
		item := profileSummary{
			Name:             p.Name,
			DisplayName:      p.DisplayName,
			Description:      p.Description,
			Family:           p.Family,
			Placeholder:      p.Placeholder,
			Source:           p.Source,
			SourcePath:       p.SourcePath,
			BuiltinBase:      extractor.Profiles().HasBuiltin(name),
			SupportedObjects: objs,
		}
		if raw != nil {
			item.Extends = raw.Extends
		}
		if p.JDBC != nil {
			item.HasJDBC = true
			item.DriverClass = p.JDBC.DriverClass
			item.JarGlobs = p.JDBC.JarGlobs
		} else if jp, ok := owljdbc.ProfileFor(dbconn.AgentProfileType(name)); ok {
			item.HasJDBC = true
			item.DriverClass = jp.DriverClass
			item.JarGlobs = jp.JarGlobs
		}
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{
		"profiles_dir": paths.ProfilesDir(),
		"profiles":     items,
	})
}

func (s *Server) handleGetProfileIRSchema(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object_order": profile.ObjectOrder,
		"objects":      profile.IRSchemas(),
		"transforms":   profile.SupportedTransforms,
		"enrich_hooks": profile.SupportedEnrichHooks,
	})
}

func (s *Server) handleGetProfile(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(strings.TrimSpace(r.PathValue("name")))
	if name == "" {
		writeError(w, http.StatusBadRequest, "profile name is required")
		return
	}
	resolved, err := extractor.ResolveProfile(name)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	resolvedYAML, err := profile.RenderYAML(resolved)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	raw, _ := extractor.Profiles().Raw(resolved.Name)
	rawYAML := ""
	if raw != nil {
		rawYAML = raw.RawYAML
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":          resolved.Name,
		"source":        resolved.Source,
		"source_path":   resolved.SourcePath,
		"builtin_base":  extractor.Profiles().HasBuiltin(resolved.Name),
		"profile":       resolved,
		"resolved_yaml": resolvedYAML,
		"raw_yaml":      rawYAML,
	})
}

func (s *Server) handlePutProfile(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(strings.TrimSpace(r.PathValue("name")))
	var req struct {
		YAML string `json:"yaml"`
	}
	if !decodeJSON(w, r, &req, maxBodyBytes) {
		return
	}
	if strings.TrimSpace(req.YAML) == "" {
		writeError(w, http.StatusBadRequest, "yaml content is required")
		return
	}
	resolved, err := profilestore.Default().Save(name, []byte(req.YAML))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	resolvedYAML, _ := profile.RenderYAML(resolved)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"name":          resolved.Name,
		"source":        resolved.Source,
		"source_path":   resolved.SourcePath,
		"builtin_base":  extractor.Profiles().HasBuiltin(resolved.Name),
		"profile":       resolved,
		"resolved_yaml": resolvedYAML,
	})
}

func (s *Server) handleDeleteProfile(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(strings.TrimSpace(r.PathValue("name")))
	if name == "" {
		writeError(w, http.StatusBadRequest, "profile name is required")
		return
	}
	if err := profilestore.Default().Delete(name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"name":         name,
		"reverted":     extractor.Profiles().HasBuiltin(name),
	})
}

// handleDryRunProfile executes a single metadata object query live against a
// datasource or DSN using either the saved profile or an unsaved draft_yaml,
// returning the executed SQL, raw result rows, and mapped canonical IR objects.
func (s *Server) handleDryRunProfile(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(strings.TrimSpace(r.PathValue("name")))
	var req struct {
		Datasource   string `json:"datasource"`
		Type         string `json:"type"`
		DSN          string `json:"dsn"`
		Schema       string `json:"schema"`
		Channel      string `json:"channel"`
		AgentJarsDir string `json:"agent_jars_dir"`
		CompatMode   string `json:"compat_mode"`
		ObjectType   string `json:"object_type"`
		DraftYAML    string `json:"draft_yaml"`
		Limit        int    `json:"limit"`
	}
	if !decodeJSON(w, r, &req, maxBodyBytes) {
		return
	}

	if req.ObjectType == "" {
		req.ObjectType = "tables"
	}
	if req.Limit <= 0 || req.Limit > 200 {
		req.Limit = 20
	}

	// Resolve target profile (draft YAML takes precedence so users can test edits before saving).
	var resolved *profile.Profile
	var err error
	if strings.TrimSpace(req.DraftYAML) != "" {
		draft, perr := profile.Parse([]byte(req.DraftYAML))
		if perr != nil {
			writeError(w, http.StatusBadRequest, "YAML 解析失败: "+perr.Error())
			return
		}
		if draft.Name == "" {
			draft.Name = name
		}
		resolved, err = extractor.Profiles().ResolveDraft(draft)
		if err != nil {
			writeError(w, http.StatusBadRequest, "Profile 继承解析失败: "+err.Error())
			return
		}
		if err := profile.Validate(resolved); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	} else {
		resolved, err = extractor.ResolveProfile(name)
		if err != nil {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
	}

	// Resolve connection info (named datasource or inline type+dsn).
	dbType := strings.TrimSpace(req.Type)
	rawDSN := strings.TrimSpace(req.DSN)
	schema := strings.TrimSpace(req.Schema)
	channel := strings.TrimSpace(req.Channel)
	compatMode := strings.TrimSpace(req.CompatMode)
	agentCfg := s.effectiveAgentConfig()

	if req.Datasource != "" && rawDSN == "" {
		st, serr := s.dsStore()
		if serr != nil {
			writeError(w, http.StatusInternalServerError, "data source store: "+serr.Error())
			return
		}
		rec, rerr := st.ResolveRecord(req.Datasource)
		if rerr != nil {
			writeError(w, http.StatusBadRequest, "数据源不存在: "+rerr.Error())
			return
		}
		if dbType == "" {
			dbType = rec.Type
		}
		rawDSN = rec.DSN
		if schema == "" {
			schema = rec.Schema
		}
		if channel == "" && rec.Channel != "" {
			channel = rec.Channel
		}
		if compatMode == "" && rec.CompatMode != "" {
			compatMode = rec.CompatMode
		}
		if req.AgentJarsDir == "" && rec.AgentJarsDir != "" {
			req.AgentJarsDir = rec.AgentJarsDir
		}
	} else if rawDSN != "" {
		resolvedDSN, refSchema, rerr := s.resolveDSNRef(rawDSN)
		if rerr != nil {
			writeError(w, http.StatusBadRequest, "data source: "+rerr.Error())
			return
		}
		rawDSN = resolvedDSN
		if schema == "" {
			schema = refSchema
		}
	}

	if dbType == "" {
		dbType = resolved.Name
	}
	if rawDSN == "" {
		writeError(w, http.StatusBadRequest, "请选择一个数据源或填写 DSN 后再试跑")
		return
	}
	if channel == "" {
		channel = dbconn.ChannelAuto
	}
	if strings.TrimSpace(req.AgentJarsDir) != "" {
		agentCfg.JarsDir = strings.TrimSpace(req.AgentJarsDir)
	}

	cfg := config.DBConfig{
		Type:       dbType,
		DSN:        rawDSN,
		Schema:     schema,
		Channel:    channel,
		CompatMode: compatMode,
		Agent:      agentCfg,
	}
	resolvedCh, err := dbconn.ResolveChannel(cfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if resolvedCh == dbconn.ChannelAgent {
		if _, err := owlagent.EnsureAgentJar(owljdbc.JarSearchDirs(cfg.Agent.JarsDir), cfg.Agent.AgentJar); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	db, err := service.OpenDB(cfg)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               false,
			"resolved_channel": resolvedCh,
			"error":            "连接失败: " + err.Error(),
		})
		return
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               false,
			"resolved_channel": resolvedCh,
			"error":            "Ping 失败: " + err.Error(),
		})
		return
	}

	yq := extractor.NewYAMLQuerier(resolved, nil, nil)
	dryRes := yq.DryRunObject(ctx, db, req.ObjectType, schema, req.Limit)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               dryRes.Error == "",
		"resolved_channel": resolvedCh,
		"dry_run":          dryRes,
	})
}
