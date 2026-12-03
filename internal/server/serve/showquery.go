package serve

import (
	"net/http"
	"strings"

	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor/profile"
)

func (s *Server) handleShowQuery(w http.ResponseWriter, r *http.Request) {
	dialect := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("dialect")))
	if dialect == "" {
		writeError(w, http.StatusBadRequest, "dialect query parameter is required")
		return
	}

	resolved, err := extractor.ResolveProfile(dialect)
	if err != nil {
		writeError(w, http.StatusBadRequest, "unsupported dialect: "+dialect)
		return
	}

	objectType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("object_type")))
	types := profile.ObjectOrder
	if objectType != "" {
		types = []string{profile.CanonicalObjectName(objectType)}
	}

	results := make(map[string]string)
	specs := make(map[string]*profile.QuerySpec)
	for _, ot := range types {
		spec, _ := extractor.GetQuerySpec(dialect, ot)
		if spec != nil {
			results[ot] = strings.TrimSpace(spec.SQL)
			specs[ot] = spec
		}
	}
	yml, _ := profile.RenderYAML(resolved)

	writeJSON(w, http.StatusOK, map[string]any{
		"dialect":        dialect,
		"profile_name":   resolved.Name,
		"profile_source": resolved.Source,
		"object_types":   results,
		"queries":        specs,
		"yaml":           yml,
	})
}
