package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestValidateJvmOpts(t *testing.T) {
	got, err := ValidateJvmOpts([]string{" -Xmx256m ", "", "-XX:+UseSerialGC", "  "})
	if err != nil {
		t.Fatalf("ValidateJvmOpts: %v", err)
	}
	if want := []string{"-Xmx256m", "-XX:+UseSerialGC"}; !reflect.DeepEqual(got, want) {
		t.Errorf("cleaned = %#v, want %#v", got, want)
	}
	if got, err := ValidateJvmOpts(nil); err != nil || got != nil {
		t.Errorf("empty = %#v, %v", got, err)
	}
	if got, err := ValidateJvmOpts([]string{"", " "}); err != nil || got != nil {
		t.Errorf("blank entries = %#v, %v", got, err)
	}
	for _, bad := range [][]string{
		{"Xmx256m"},        // no leading dash
		{"-"},              // dash alone
		{"-Xmx 256m"},      // embedded space would split into two argv entries
		{"-Dfoo=bar\tbaz"}, // any whitespace
		{"-Dname=a value"}, // spaces in a property
	} {
		if _, err := ValidateJvmOpts(bad); err == nil {
			t.Errorf("ValidateJvmOpts(%q) accepted", bad)
		} else if !strings.Contains(err.Error(), "agent.jvm_opts") {
			t.Errorf("error for %q lacks field name: %v", bad, err)
		}
	}
}

// agent.jvm_opts travels from the config file through ApplyDefaults into the
// per-endpoint agent settings the sidecar is launched with, and back out
// through MarshalYAML (config init round-trips).
func TestAgentJvmOpts_ConfigAndInheritance(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OWL_MIGRATE_HOME", home)
	dir := t.TempDir()
	path := filepath.Join(dir, "migrate.yaml")
	yml := `metadata: {type: csv}
agent:
  jvm_opts: ["-Xmx256m", " -XX:+UseSerialGC "]
source: {type: oracle, agent: {jvm_opts: ["-Xmx128m"]}}
target: {type: oracle}
`
	if err := os.WriteFile(path, []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	global := []string{"-Xmx256m", "-XX:+UseSerialGC"}
	if !reflect.DeepEqual(cfg.Agent.JvmOpts, global) {
		t.Errorf("agent.jvm_opts = %#v, want %#v", cfg.Agent.JvmOpts, global)
	}
	if want := []string{"-Xmx128m"}; !reflect.DeepEqual(cfg.Source.Agent.JvmOpts, want) {
		t.Errorf("source.agent.jvm_opts = %#v, want its own %#v", cfg.Source.Agent.JvmOpts, want)
	}
	if !reflect.DeepEqual(cfg.Target.Agent.JvmOpts, global) {
		t.Errorf("target.agent.jvm_opts = %#v, want inherited %#v", cfg.Target.Agent.JvmOpts, global)
	}

	// MarshalYAML carries the section (init/migrate --config rewrites).
	out, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(out), "jvm_opts") || !strings.Contains(string(out), "-Xmx256m") {
		t.Errorf("marshalled config lost jvm_opts:\n%s", out)
	}
	// An empty agent section stays omitted.
	bare, _ := yaml.Marshal(&Config{Metadata: MetadataConfig{Type: "csv"}})
	if strings.Contains(string(bare), "agent:") {
		t.Errorf("empty agent section emitted:\n%s", bare)
	}

	// A bare config inherits the persistent ~/.owl/migrate/agent.yaml.
	if err := os.WriteFile(filepath.Join(home, "agent.yaml"), []byte("jvm_opts:\n  - -Xmx512m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bareCfg := &Config{}
	bareCfg.ApplyDefaults()
	if want := []string{"-Xmx512m"}; !reflect.DeepEqual(bareCfg.Agent.JvmOpts, want) ||
		!reflect.DeepEqual(bareCfg.Source.Agent.JvmOpts, want) || !reflect.DeepEqual(bareCfg.Target.Agent.JvmOpts, want) {
		t.Errorf("global agent.yaml not inherited: agent=%#v source=%#v target=%#v",
			bareCfg.Agent.JvmOpts, bareCfg.Source.Agent.JvmOpts, bareCfg.Target.Agent.JvmOpts)
	}
}

func TestLoadRejectsBadJvmOpts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(path, []byte("metadata: {type: csv}\nagent:\n  jvm_opts: [\"not-an-option\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "agent.jvm_opts") {
		t.Fatalf("Load = %v, want agent.jvm_opts validation error", err)
	}
}
