package paths

import (
	"os"
	"path/filepath"
)

var homeDirFunc = os.UserHomeDir

const (
	EnvHome   = "OWL_MIGRATE_HOME"
	EnvConfig = "OWL_MIGRATE_CONFIG"
	EnvDBPath = "OWL_MIGRATE_DB_PATH"
	EnvLogDir = "OWL_MIGRATE_LOG_DIR"
)

func Home() string {
	if v := os.Getenv(EnvHome); v != "" {
		os.MkdirAll(v, 0755)
		return v
	}
	home, err := homeDirFunc()
	if err != nil || home == "" {
		// os.UserHomeDir failed. Falling back to a shared, predictable /tmp
		// path would place the credential stores (datasources, AI keys,
		// profiles) where other local users can read or pre-create them via a
		// symlink — refuse instead of silently degrading security.
		return ""
	}
	dir := filepath.Join(home, ".owl", "migrate")
	os.MkdirAll(dir, 0700)
	return dir
}

func ConfigFile() string {
	if v := os.Getenv(EnvConfig); v != "" {
		return v
	}
	return filepath.Join(Home(), "migrate.yaml")
}

func DBPath() string {
	if v := os.Getenv(EnvDBPath); v != "" {
		return v
	}
	return filepath.Join(Home(), "owl-migrate.db")
}

func LogDir() string {
	if v := os.Getenv(EnvLogDir); v != "" {
		return v
	}
	return filepath.Join(Home(), "logs")
}

func ConfigLibraryDir() string {
	return filepath.Join(Home(), "configs", "library")
}

func DataSourcesDir() string {
	return filepath.Join(Home(), "datasources")
}

// ProfilesDir stores user-defined and overridden YAML metadata/JDBC profiles
// (~/.owl/migrate/profiles/<type>.yaml).
func ProfilesDir() string {
	return filepath.Join(Home(), "profiles")
}

// JarsDir is the default persistent directory for uploaded JDBC driver JARs
// and owl-agent.jar (~/.owl/migrate/jars).
func JarsDir() string {
	return filepath.Join(Home(), "jars")
}

// AgentSettingsFile persists global agent channel settings (jars_dir, agent_jar,
// java_home) shared across configs and worker subprocesses.
func AgentSettingsFile() string {
	return filepath.Join(Home(), "agent.yaml")
}

// AISessionsDir is where the optional AI conversation-session database lives.
func AISessionsDir() string {
	return filepath.Join(Home(), "ai", "sessions")
}

func TempDir() string {
	return filepath.Join(Home(), "temp")
}

func HeartbeatPath() string {
	return filepath.Join(TempDir(), "owl-migrate-master.heartbeat")
}

func ServeLockPath() string {
	return filepath.Join(Home(), "serve.lock")
}

func ResolveConfigPath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if _, err := os.Stat("migrate.yaml"); err == nil {
		return "migrate.yaml"
	}
	if v := os.Getenv(EnvConfig); v != "" {
		return v
	}
	return filepath.Join(Home(), "migrate.yaml")
}
