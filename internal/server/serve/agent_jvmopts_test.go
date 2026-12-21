package serve

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cangyunye/go-owl-migrate/internal/paths"
)

// agent.jvm_opts is editable through the drivers page settings like the other
// agent fields: saved to ~/.owl/migrate/agent.yaml, echoed by GET, and an
// entry that is not a JVM option is refused before it reaches a sidecar
// command line.
func TestAgentSettingsJvmOptsRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OWL_MIGRATE_HOME", home)
	srv := NewServer(Config{})
	h := srv.Handler()

	put := func(opts []string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"jars_dir":  paths.JarsDir(),
			"agent_jar": "",
			"java_home": "",
			"jvm_opts":  opts,
		})
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest("PUT", "/api/v1/agent/settings", bytes.NewReader(body)))
		return rr
	}

	if rr := put([]string{"-Xmx256m", " -XX:+UseSerialGC "}); rr.Code != 200 {
		t.Fatalf("PUT jvm_opts = %d: %s", rr.Code, rr.Body.String())
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/agent/settings", nil))
	if rr.Code != 200 {
		t.Fatalf("GET settings = %d: %s", rr.Code, rr.Body.String())
	}
	var got struct {
		JvmOpts []string `json:"jvm_opts"`
		// saved is the raw AgentConfig (yaml tags only), so its JSON keys are
		// the Go field names.
		Saved struct {
			JvmOpts []string `json:"JvmOpts"`
		} `json:"saved"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []string{"-Xmx256m", "-XX:+UseSerialGC"}
	if len(got.JvmOpts) != 2 || got.JvmOpts[0] != want[0] || got.JvmOpts[1] != want[1] {
		t.Errorf("GET jvm_opts = %#v, want %#v", got.JvmOpts, want)
	}
	if len(got.Saved.JvmOpts) != 2 || got.Saved.JvmOpts[0] != want[0] {
		t.Errorf("GET saved.jvm_opts = %#v, want %#v", got.Saved.JvmOpts, want)
	}
	raw, err := os.ReadFile(filepath.Join(home, "agent.yaml"))
	if err != nil || !strings.Contains(string(raw), "-Xmx256m") {
		t.Errorf("agent.yaml = %q, err = %v", raw, err)
	}

	if rr := put([]string{"not-an-option"}); rr.Code != 400 {
		t.Errorf("PUT invalid jvm_opts = %d, want 400: %s", rr.Code, rr.Body.String())
	}
}
