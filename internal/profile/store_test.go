package profilestore

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cangyunye/owljdbc"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor"
)

func TestStoreSaveSyncDeleteAndJDBCRegistration(t *testing.T) {
	dir := t.TempDir()
	st := Open(dir)

	const yml = `version: 1
name: customgdb
display_name: "Custom GoldenDB"
extends: goldendb-mysql
family: mysql
jdbc:
  driver_class: com.custom.gdb.Driver
  jar_globs: ["custom-gdb-*.jar"]
  url_template: "jdbc:mysql://{host}:{port}/{database}"
  dsn_syntax: mysql-tcp
queries:
  tables:
    sql: "SELECT table_name FROM information_schema.tables WHERE table_schema = ?"
    binds: ["schema"]
    mapping:
      table_name: table_name
`
	resolved, err := st.Save("customgdb", []byte(yml))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	defer st.Delete("customgdb")

	if resolved.Name != "customgdb" || resolved.Source != "custom" {
		t.Fatalf("resolved = %+v", resolved)
	}
	if !owljdbc.HasProfile("customgdb") {
		t.Errorf("expected customgdb registered in owljdbc")
	}
	if extractor.GetQuerySQL("customgdb", "columns") == "" {
		t.Errorf("expected columns inherited from goldendb-mysql")
	}

	// Reload from disk via SyncIntoRegistry
	if err := st.SyncIntoRegistry(); err != nil {
		t.Fatalf("SyncIntoRegistry: %v", err)
	}
	if _, err := extractor.ResolveProfile("customgdb"); err != nil {
		t.Fatalf("ResolveProfile after sync: %v", err)
	}

	// Reject path traversal
	if _, err := st.Save("../escape", []byte(yml)); err == nil {
		t.Fatalf("expected error for path traversal name")
	}
}

func TestAgentSettingsRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OWL_MIGRATE_HOME", home)

	jarsDir := filepath.Join(home, "custom-jars")
	want := config.AgentConfig{
		JarsDir:  jarsDir,
		JavaHome: "/usr/lib/jvm/java-17",
	}
	if err := SaveAgentSettings(want); err != nil {
		t.Fatalf("SaveAgentSettings: %v", err)
	}
	got, err := LoadAgentSettings()
	if err != nil {
		t.Fatalf("LoadAgentSettings: %v", err)
	}
	if got.JarsDir != want.JarsDir || got.JavaHome != want.JavaHome {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	// Config.ApplyDefaults should inherit global agent settings when unset.
	cfg := &config.Config{}
	cfg.ApplyDefaults()
	if cfg.Agent.JarsDir != want.JarsDir || cfg.Source.Agent.JarsDir != want.JarsDir {
		t.Fatalf("ApplyDefaults did not inherit global agent settings: %+v / %+v", cfg.Agent, cfg.Source.Agent)
	}
}

// Regression: two concurrent Saves of the same profile used to interleave on
// the fixed <name>.yaml.tmp file, corrupting the YAML or failing the rename.
// With the store lock + unique temp names, every concurrent writer commits
// atomically and the final file parses.
func TestSaveConcurrentSameProfile(t *testing.T) {
	dir := t.TempDir()
	s := Open(dir)

	const writers = 8
	done := make(chan error, writers)
	for i := 0; i < writers; i++ {
		i := i
		go func() {
			yaml := fmt.Sprintf("version: 1\nname: racey\nfamily: mysql\nnote: writer-%d\n", i)
			_, err := s.Save("racey", []byte(yaml))
			done <- err
		}()
	}
	for i := 0; i < writers; i++ {
		if err := <-done; err != nil {
			t.Fatalf("concurrent save %d failed: %v", i, err)
		}
	}

	list, err := s.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "racey" {
		t.Fatalf("profiles on disk = %+v, want exactly one parseable 'racey'", list)
	}
	// No temp leftovers.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}
