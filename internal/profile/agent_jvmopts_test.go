package profilestore

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cangyunye/go-owl-migrate/internal/config"
)

// The persistent ~/.owl/migrate/agent.yaml carries jvm_opts alongside
// jars_dir/agent_jar/java_home; entries are trimmed, blanks dropped, and an
// invalid option is refused before it reaches a sidecar command line.
func TestAgentSettingsJvmOpts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OWL_MIGRATE_HOME", home)

	in := config.AgentConfig{JvmOpts: []string{" -Xmx256m ", "", "  ", "-XX:+UseSerialGC"}}
	if err := SaveAgentSettings(in); err != nil {
		t.Fatalf("SaveAgentSettings: %v", err)
	}
	got, err := LoadAgentSettings()
	if err != nil {
		t.Fatalf("LoadAgentSettings: %v", err)
	}
	want := []string{"-Xmx256m", "-XX:+UseSerialGC"}
	if !reflect.DeepEqual(got.JvmOpts, want) {
		t.Fatalf("jvm_opts = %#v, want %#v", got.JvmOpts, want)
	}
	// The file on disk is the documented YAML spelling.
	raw, _ := os.ReadFile(filepath.Join(home, "agent.yaml"))
	if !strings.Contains(string(raw), "jvm_opts") || !strings.Contains(string(raw), "-Xmx256m") {
		t.Errorf("agent.yaml lacks jvm_opts:\n%s", raw)
	}

	if err := SaveAgentSettings(config.AgentConfig{JvmOpts: []string{"bogus"}}); err == nil {
		t.Fatal("an option without the leading dash must be refused")
	}
	// The refused save must not have replaced the good file.
	if again, _ := LoadAgentSettings(); !reflect.DeepEqual(again.JvmOpts, want) {
		t.Errorf("rejected save clobbered agent.yaml: %#v", again.JvmOpts)
	}

	// Loading it back into a config inherits into source/target.
	cfg := &config.Config{}
	cfg.ApplyDefaults()
	if !reflect.DeepEqual(cfg.Source.Agent.JvmOpts, want) || !reflect.DeepEqual(cfg.Target.Agent.JvmOpts, want) {
		t.Errorf("source/target did not inherit jvm_opts: %#v %#v", cfg.Source.Agent.JvmOpts, cfg.Target.Agent.JvmOpts)
	}
}
