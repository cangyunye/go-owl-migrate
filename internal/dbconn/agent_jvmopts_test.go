package dbconn

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cangyunye/go-owl-migrate/internal/config"
)

// agent.jvm_opts reaches the owljdbc connection config the sidecar JVM is
// launched from (owljdbc appends Config.JvmOpts before -cp), and a copy is
// taken so later config edits cannot alias the slice.
func TestBuildAgentConfigCarriesJvmOpts(t *testing.T) {
	dir := t.TempDir()
	for _, jar := range []string{"owl-agent.jar", "ojdbc11.jar"} {
		if err := os.WriteFile(filepath.Join(dir, jar), []byte("jar"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	opts := []string{"-Xmx256m", "-XX:+UseSerialGC"}
	cfg := config.DBConfig{
		Type:  "oracle",
		DSN:   "oracle://u:p@127.0.0.1:1521/ORCL",
		Agent: config.AgentConfig{JarsDir: dir, JvmOpts: opts},
	}
	ac, err := buildAgentConfig(cfg)
	if err != nil {
		t.Fatalf("buildAgentConfig: %v", err)
	}
	if !reflect.DeepEqual(ac.JvmOpts, opts) {
		t.Fatalf("JvmOpts = %#v, want %#v", ac.JvmOpts, opts)
	}
	opts[0] = "-Xmx1g"
	if ac.JvmOpts[0] != "-Xmx256m" {
		t.Errorf("ac.JvmOpts aliases the config slice: %#v", ac.JvmOpts)
	}
}
