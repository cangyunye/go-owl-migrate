package profile

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Registry manages layered metadata profiles:
//   - builtin: embedded profiles shipped with the binary
//   - user:    persistent overrides/custom profiles from ~/.owl/migrate/profiles/
//   - local:   transient config-scoped overrides (optional)
//
// Resolution order for name N: local[N] > user[N] > builtin[N].
// If a user/local profile has the same name as a builtin profile and either
// omits `extends` or sets `extends: <same-name>`, it inherits from builtin[N]
// (self-override), so users can tweak a single query without copying the entire
// built-in YAML.
type Registry struct {
	mu      sync.RWMutex
	builtin map[string]*Profile
	user    map[string]*Profile
	local   map[string]*Profile
	// resolved memoizes resolveLocked results keyed by visit key (plain name,
	// or "builtin:<name>" for builtin-only resolution). Full inheritance
	// resolution deep-copies every layer and rewrites every SQL's
	// placeholders on each level — without the memo, every Resolve of a
	// 4-level chain redoes 4 clones + merges + dozens of rewrites. Cleared on
	// any layer write; readers get a defensive Clone.
	resolved map[string]*Profile
}

// NewRegistry creates an empty layered Registry.
func NewRegistry() *Registry {
	return &Registry{
		builtin:  make(map[string]*Profile),
		user:     make(map[string]*Profile),
		local:    make(map[string]*Profile),
		resolved: make(map[string]*Profile),
	}
}

// invalidate drops the resolved-profile memo; callers hold the write lock.
func (r *Registry) invalidate() {
	r.resolved = make(map[string]*Profile)
}

// SetBuiltins loads parsed built-in profiles into the base layer.
func (r *Registry) SetBuiltins(profiles []*Profile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.builtin = make(map[string]*Profile, len(profiles))
	for _, p := range profiles {
		if p == nil || p.Name == "" {
			continue
		}
		cp := p.Clone()
		cp.Source = "builtin"
		cp.BuiltinBase = true
		r.builtin[cp.Name] = cp
	}
	r.invalidate()
}

// SetUserProfiles replaces the persistent user layer (e.g. from ~/.owl/migrate/profiles/).
func (r *Registry) SetUserProfiles(profiles []*Profile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.user = make(map[string]*Profile, len(profiles))
	for _, p := range profiles {
		if p == nil || p.Name == "" {
			continue
		}
		cp := p.Clone()
		if _, hasBuiltin := r.builtin[cp.Name]; hasBuiltin {
			cp.Source = "override"
			cp.BuiltinBase = true
		} else {
			cp.Source = "custom"
		}
		r.user[cp.Name] = cp
	}
	r.invalidate()
}

// PutUserProfile inserts or updates one profile in the persistent user layer.
func (r *Registry) PutUserProfile(p *Profile) {
	if p == nil || p.Name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := p.Clone()
	if _, hasBuiltin := r.builtin[cp.Name]; hasBuiltin {
		cp.Source = "override"
		cp.BuiltinBase = true
	} else {
		cp.Source = "custom"
	}
	r.user[cp.Name] = cp
	r.invalidate()
}

// DeleteUserProfile removes a user override/custom profile (restoring builtin if any).
func (r *Registry) DeleteUserProfile(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.user, strings.ToLower(strings.TrimSpace(name)))
	r.invalidate()
}

// SetLocalProfiles sets transient config-scoped overrides.
func (r *Registry) SetLocalProfiles(profiles []*Profile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.local = make(map[string]*Profile, len(profiles))
	for _, p := range profiles {
		if p == nil || p.Name == "" {
			continue
		}
		cp := p.Clone()
		if _, hasBuiltin := r.builtin[cp.Name]; hasBuiltin {
			cp.Source = "override"
			cp.BuiltinBase = true
		} else {
			cp.Source = "custom"
		}
		r.local[cp.Name] = cp
	}
	r.invalidate()
}

// Has reports whether name exists in any layer.
func (r *Registry) Has(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, ok := r.local[n]; ok {
		return true
	}
	if _, ok := r.user[n]; ok {
		return true
	}
	_, ok := r.builtin[n]
	return ok
}

// HasBuiltin reports whether name exists in the embedded built-in layer.
func (r *Registry) HasBuiltin(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.builtin[n]
	return ok
}

// Raw returns the top-most unmerged Profile for name.
func (r *Registry) Raw(name string) (*Profile, bool) {
	n := strings.ToLower(strings.TrimSpace(name))
	r.mu.RLock()
	defer r.mu.RUnlock()
	if p, ok := r.local[n]; ok {
		return p.Clone(), true
	}
	if p, ok := r.user[n]; ok {
		return p.Clone(), true
	}
	if p, ok := r.builtin[n]; ok {
		return p.Clone(), true
	}
	return nil, false
}

// ListNames returns all known profile names sorted alphabetically.
func (r *Registry) ListNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	seen := make(map[string]bool)
	for k := range r.builtin {
		seen[k] = true
	}
	for k := range r.user {
		seen[k] = true
	}
	for k := range r.local {
		seen[k] = true
	}
	names := make([]string, 0, len(seen))
	for k := range seen {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// Resolve resolves name with full inheritance and self-override support.
// Results are memoized per visit key and returned as defensive clones, so
// repeated lookups (capabilities, query specs, family probes per request) do
// not re-walk the extends chain.
func (r *Registry) Resolve(name string) (*Profile, error) {
	n := strings.ToLower(strings.TrimSpace(name))
	r.mu.RLock()
	if cached, ok := r.resolved[n]; ok {
		defer r.mu.RUnlock()
		return cached.Clone(), nil
	}
	r.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	if cached, ok := r.resolved[n]; ok {
		return cached.Clone(), nil
	}
	return r.resolveLocked(n, false, map[string]bool{})
}

// ResolveDraft resolves an unsaved draft Profile against the registry's layers
// (used by Web dry-run sandbox and pre-save validation).
func (r *Registry) ResolveDraft(draft *Profile) (*Profile, error) {
	if draft == nil {
		return nil, fmt.Errorf("draft profile is nil")
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	cp := draft.Clone()
	if _, hasB := r.builtin[cp.Name]; hasB {
		cp.BuiltinBase = true
		cp.Source = "override"
	} else if cp.Source == "" {
		cp.Source = "custom"
	}

	visiting := map[string]bool{cp.Name: true}
	var resolved *Profile
	switch {
	case cp.Extends != "" && cp.Extends != cp.Name:
		parent, err := r.resolveLocked(cp.Extends, false, visiting)
		if err != nil {
			return nil, fmt.Errorf("extends %q: %w", cp.Extends, err)
		}
		resolved = Merge(parent, cp)
	case (cp.Extends == "" || cp.Extends == cp.Name) && cp.BuiltinBase:
		parent, err := r.resolveLocked(cp.Name, true, visiting)
		if err != nil {
			return nil, err
		}
		resolved = Merge(parent, cp)
	default:
		resolved = cp
	}
	applyResolvedDefaults(resolved)
	return resolved, nil
}

func (r *Registry) resolveLocked(name string, builtinOnly bool, visiting map[string]bool) (*Profile, error) {
	visitKey := name
	if builtinOnly {
		visitKey = "builtin:" + name
	}
	if visiting[visitKey] {
		return nil, fmt.Errorf("cyclic metadata profile inheritance involving %q", name)
	}

	var raw *Profile
	if builtinOnly {
		raw = r.builtin[name]
	} else if p, ok := r.local[name]; ok {
		raw = p
	} else if p, ok := r.user[name]; ok {
		raw = p
	} else {
		raw = r.builtin[name]
	}
	if raw == nil {
		return nil, fmt.Errorf("metadata profile %q not found", name)
	}

	if cached, ok := r.resolved[visitKey]; ok {
		return cached.Clone(), nil
	}

	visiting[visitKey] = true
	defer delete(visiting, visitKey)

	var resolved *Profile
	hasBuiltin := r.builtin[name] != nil
	isOverride := !builtinOnly && hasBuiltin && raw != r.builtin[name]

	switch {
	case isOverride && (raw.Extends == "" || raw.Extends == name):
		// User/local profile overrides the builtin profile of the same name.
		parent, err := r.resolveLocked(name, true, visiting)
		if err != nil {
			return nil, err
		}
		resolved = Merge(parent.Clone(), raw)
	case raw.Extends != "":
		parent, err := r.resolveLocked(raw.Extends, false, visiting)
		if err != nil {
			return nil, fmt.Errorf("profile %q extends %q: %w", name, raw.Extends, err)
		}
		resolved = Merge(parent.Clone(), raw)
	default:
		resolved = raw.Clone()
	}

	applyResolvedDefaults(resolved)
	if r.resolved == nil {
		r.resolved = make(map[string]*Profile)
	}
	r.resolved[visitKey] = resolved
	// The memo holds the master copy; every caller gets a clone so later
	// mutations (Merge into a draft, caller tweaks) never leak into it.
	return resolved.Clone(), nil
}

func applyResolvedDefaults(resolved *Profile) {
	if resolved.Placeholder == "" {
		switch resolved.Family {
		case "oracle":
			resolved.Placeholder = ":N"
		case "postgres":
			resolved.Placeholder = "$N"
		default:
			resolved.Placeholder = "?"
		}
	}
	if resolved.SchemaCase == "" {
		resolved.SchemaCase = "preserve"
	}
	if resolved.Placeholder != "" {
		for _, q := range resolved.Queries {
			if q == nil {
				continue
			}
			if q.SQL != "" {
				q.SQL = RewritePlaceholders(q.SQL, resolved.Placeholder)
			}
			for i, fsql := range q.FallbackSQL {
				q.FallbackSQL[i] = RewritePlaceholders(fsql, resolved.Placeholder)
			}
		}
	}
}
