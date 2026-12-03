package profiles

import (
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor/profile"
)

//go:embed *.yaml
var builtinFS embed.FS

// LoadBuiltins parses and returns every embedded built-in metadata profile.
func LoadBuiltins() ([]*profile.Profile, error) {
	entries, err := fs.ReadDir(builtinFS, ".")
	if err != nil {
		return nil, fmt.Errorf("read embedded metadata profiles: %w", err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var out []*profile.Profile
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		data, err := builtinFS.ReadFile(e.Name())
		if err != nil {
			return nil, fmt.Errorf("read embedded %s: %w", e.Name(), err)
		}
		p, err := profile.Parse(data)
		if err != nil {
			return nil, fmt.Errorf("parse embedded %s: %w", e.Name(), err)
		}
		p.Source = "builtin"
		p.BuiltinBase = true
		out = append(out, p)
	}
	return out, nil
}
