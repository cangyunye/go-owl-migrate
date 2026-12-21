// Package profilestore manages persistent user-defined and overridden YAML
// metadata/JDBC profiles (~/.owl/migrate/profiles/*.yaml) and global agent
// settings (~/.owl/migrate/agent.yaml), synchronizing them into extractor,
// owljdbc, and dsnfields at startup and on every Web/CLI edit.
package profilestore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/cangyunye/owljdbc"
	"gopkg.in/yaml.v3"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/dsnfields"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor/profile"
	"github.com/cangyunye/go-owl-migrate/internal/paths"
)

const ext = ".yaml"

var validNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Store manages a directory of user YAML metadata/JDBC profiles.
type Store struct {
	dir string
	// mu serializes write paths (Save/Delete): two concurrent Web requests
	// saving the same profile must not interleave temp-file writes or leave
	// disk and the in-memory registry permanently diverged. Reads stay
	// lock-free — writes commit via atomic rename, so a reader sees either
	// the old or the new file.
	mu sync.Mutex
}

// agentSettingsMu serializes LoadAgentSettings-modify-SaveAgentSettings
// sequences across callers (PUT /agent/settings, ensure-jar, upload).
var agentSettingsMu sync.Mutex

// Open returns a Store rooted at dir.
func Open(dir string) *Store {
	return &Store{dir: dir}
}

// Default opens the global store under ~/.owl/migrate/profiles.
func Default() *Store {
	return Open(paths.ProfilesDir())
}

// Dir returns the store root directory.
func (s *Store) Dir() string { return s.dir }

// SanitizeName normalizes and validates a profile name (lowercase alphanumeric,
// hyphens, underscores).
func SanitizeName(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	if !validNameRe.MatchString(name) {
		return "", fmt.Errorf("invalid profile name %q: use lowercase letters, digits, '-' or '_' (max 64 chars)", raw)
	}
	return name, nil
}

func (s *Store) safePath(name string) (string, error) {
	clean, err := SanitizeName(name)
	if err != nil {
		return "", err
	}
	dirAbs, err := filepath.Abs(s.dir)
	if err != nil {
		return "", err
	}
	p := filepath.Join(dirAbs, clean+ext)
	if !strings.HasPrefix(p, dirAbs+string(os.PathSeparator)) {
		return "", errors.New("invalid profile name")
	}
	return p, nil
}

// LoadAll parses every *.yaml file in the store directory.
func (s *Store) LoadAll() ([]*profile.Profile, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read profiles dir %q: %w", s.dir, err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	var out []*profile.Profile
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ext) {
			continue
		}
		full := filepath.Join(s.dir, e.Name())
		raw, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		p, err := profile.Parse(raw)
		if err != nil {
			continue
		}
		if p.Name == "" {
			p.Name = strings.TrimSuffix(e.Name(), ext)
		}
		p.SourcePath = full
		out = append(out, p)
	}
	return out, nil
}

// Save parses, validates (including inheritance resolution against the live
// extractor.Profiles() registry), writes <name>.yaml atomically, updates the
// in-memory registry, and hot-registers any JDBC section into owljdbc/dsnfields.
func (s *Store) Save(name string, rawYAML []byte) (*profile.Profile, error) {
	clean, err := SanitizeName(name)
	if err != nil {
		return nil, err
	}
	p, err := profile.Parse(rawYAML)
	if err != nil {
		return nil, err
	}
	if p.Name == "" {
		p.Name = clean
	} else if p.Name != clean {
		return nil, fmt.Errorf("yaml name %q does not match target profile %q", p.Name, clean)
	}

	resolved, err := extractor.Profiles().ResolveDraft(p)
	if err != nil {
		return nil, err
	}
	if err := profile.Validate(resolved); err != nil {
		return nil, err
	}

	dest, err := s.safePath(clean)
	if err != nil {
		return nil, err
	}

	// Disk write and registry update happen under one lock: a concurrent Save
	// of the same profile otherwise interleaves on the shared temp file or
	// leaves the on-disk winner out of the in-memory registry.
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.dir, 0755); err != nil {
		return nil, fmt.Errorf("create profiles dir: %w", err)
	}
	// Unique temp name + rename: a fixed ".tmp" name breaks under concurrent
	// writes to the same profile (interleaved content, spurious ENOENT).
	tmp, err := os.CreateTemp(s.dir, ".tmp-"+clean+"-*")
	if err != nil {
		return nil, fmt.Errorf("write profile %q: %w", clean, err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(rawYAML); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return nil, fmt.Errorf("write profile %q: %w", clean, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return nil, fmt.Errorf("write profile %q: %w", clean, err)
	}
	if err := os.Chmod(tmpName, 0644); err != nil {
		_ = os.Remove(tmpName)
		return nil, fmt.Errorf("write profile %q: %w", clean, err)
	}
	if err := os.Rename(tmpName, dest); err != nil {
		_ = os.Remove(tmpName)
		return nil, fmt.Errorf("commit profile %q: %w", clean, err)
	}

	p.SourcePath = dest
	extractor.Profiles().PutUserProfile(p)
	if err := registerJDBCFromProfile(resolved); err != nil {
		return nil, err
	}
	return extractor.Profiles().Resolve(clean)
}

// Delete removes a user custom/override profile file and reverts to builtin (if
// any) in the live registry.
func (s *Store) Delete(name string) error {
	dest, err := s.safePath(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(dest); err != nil && !os.IsNotExist(err) {
		return err
	}
	clean, _ := SanitizeName(name)
	extractor.Profiles().DeleteUserProfile(clean)
	return nil
}

// SyncIntoRegistry loads all user profiles from disk into extractor.Profiles()
// and registers every profile carrying a JDBC section into owljdbc and
// dsnfields so agent connections and DSN forms recognize them immediately.
func (s *Store) SyncIntoRegistry() error {
	list, err := s.LoadAll()
	if err != nil {
		return err
	}
	extractor.Profiles().SetUserProfiles(list)

	// Register JDBC specs for every user profile that resolves to a valid JDBC section.
	for _, p := range list {
		resolved, err := extractor.Profiles().Resolve(p.Name)
		if err != nil {
			continue
		}
		_ = registerJDBCFromProfile(resolved)
	}
	return nil
}

func registerJDBCFromProfile(p *profile.Profile) error {
	if p == nil || p.JDBC == nil {
		return nil
	}
	if strings.TrimSpace(p.JDBC.DriverClass) == "" || len(p.JDBC.JarGlobs) == 0 {
		return nil
	}
	family := p.Family
	if family == "" {
		return nil
	}
	spec := owljdbc.ProfileSpec{
		DriverClass: p.JDBC.DriverClass,
		JarGlobs:    p.JDBC.JarGlobs,
		Family:      family,
		URLTemplate: p.JDBC.URLTemplate,
		DSNRaw:      p.JDBC.DSNRaw,
		DSNSyntax:   p.JDBC.DSNSyntax,
	}
	if err := owljdbc.RegisterSpecs(map[string]owljdbc.ProfileSpec{p.Name: spec}); err != nil {
		return fmt.Errorf("register jdbc profile %q: %w", p.Name, err)
	}
	if p.JDBC.DSNSyntax != "" {
		dsnfields.RegisterSyntaxes(map[string]string{p.Name: p.JDBC.DSNSyntax})
	}
	return nil
}

// SyncGlobal synchronizes ~/.owl/migrate/profiles/*.yaml into the live
// extractor + owljdbc + dsnfields registries. Safe to call repeatedly.
func SyncGlobal() error {
	return Default().SyncIntoRegistry()
}

// LoadAgentSettings reads global persistent agent settings from
// ~/.owl/migrate/agent.yaml. Returns zero config if the file does not exist.
func LoadAgentSettings() (config.AgentConfig, error) {
	data, err := os.ReadFile(paths.AgentSettingsFile())
	if err != nil {
		if os.IsNotExist(err) {
			return config.AgentConfig{}, nil
		}
		return config.AgentConfig{}, err
	}
	var a config.AgentConfig
	if err := yaml.Unmarshal(data, &a); err != nil {
		return config.AgentConfig{}, fmt.Errorf("parse agent settings: %w", err)
	}
	return a, nil
}

// SaveAgentSettings writes global persistent agent settings to
// ~/.owl/migrate/agent.yaml atomically. Concurrent callers (Web settings PUT
// racing an ensure-jar that persists jars_dir) serialize on a package lock;
// without it they interleave on the shared temp file or a later reader sees a
// torn rename.
func SaveAgentSettings(a config.AgentConfig) error {
	a.JarsDir = strings.TrimSpace(a.JarsDir)
	a.AgentJar = strings.TrimSpace(a.AgentJar)
	a.JavaHome = strings.TrimSpace(a.JavaHome)
	opts, err := config.ValidateJvmOpts(a.JvmOpts)
	if err != nil {
		return err
	}
	a.JvmOpts = opts
	if a.JarsDir != "" {
		if err := os.MkdirAll(a.JarsDir, 0755); err != nil {
			return fmt.Errorf("create jars_dir %q: %w", a.JarsDir, err)
		}
	}
	data, err := yaml.Marshal(a)
	if err != nil {
		return err
	}
	dest := paths.AgentSettingsFile()
	agentSettingsMu.Lock()
	defer agentSettingsMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".tmp-agent-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0600); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, dest)
}

// EffectiveJarsDir returns the directory to manage/upload JDBC JARs:
// configured jarsDir > persistent agent.yaml jars_dir > ~/.owl/migrate/jars.
func EffectiveJarsDir(configured string) string {
	if s := strings.TrimSpace(configured); s != "" {
		return s
	}
	if a, err := LoadAgentSettings(); err == nil && strings.TrimSpace(a.JarsDir) != "" {
		return strings.TrimSpace(a.JarsDir)
	}
	return paths.JarsDir()
}
