package serve

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/service"
)

// TestWithAuthScope locks the authentication boundary: the /ws exemption is
// exact (only the job WebSocket route, GET only) and query-token auth is GET
// + /download suffix only. The previous HasSuffix-based checks let
// /api/v1/profiles/ws and /api/v1/ai/session/ws bypass the token entirely.
func TestWithAuthScope(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := withAuth(next, "sekret")

	cases := []struct {
		name   string
		method string
		path   string
		query  string
		auth   string
		want   int
	}{
		{"api without token", "GET", "/api/v1/capabilities", "", "", http.StatusUnauthorized},
		{"api with bearer", "GET", "/api/v1/capabilities", "", "Bearer sekret", http.StatusOK},
		{"api wrong bearer", "GET", "/api/v1/capabilities", "", "Bearer nope", http.StatusUnauthorized},
		{"exact job ws exempt (no header possible)", "GET", "/api/v1/jobs/j1/ws", "", "", http.StatusOK},
		{"profiles/ws GET not exempt", "GET", "/api/v1/profiles/ws", "", "", http.StatusUnauthorized},
		{"profiles/ws PUT not exempt", "PUT", "/api/v1/profiles/ws", "", "", http.StatusUnauthorized},
		{"ai/session/ws DELETE not exempt", "DELETE", "/api/v1/ai/session/ws", "", "", http.StatusUnauthorized},
		{"deep path ending in ws not exempt", "GET", "/api/v1/jobs/j1/exports/ws", "", "", http.StatusUnauthorized},
		{"download with query token", "GET", "/api/v1/artifacts/download", "token=sekret", "", http.StatusOK},
		{"download with bad query token", "GET", "/api/v1/artifacts/download", "token=wrong", "", http.StatusUnauthorized},
		{"download PUT never accepts query token", "PUT", "/api/v1/artifacts/download", "token=sekret", "", http.StatusUnauthorized},
		{"download with bearer", "GET", "/api/v1/artifacts/download", "", "Bearer sekret", http.StatusOK},
		{"health exempt", "GET", "/api/v1/health", "", "", http.StatusOK},
		{"non-api path exempt", "GET", "/static/app.js", "", "", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url := tc.path
			if tc.query != "" {
				url += "?" + tc.query
			}
			req := httptest.NewRequest(tc.method, url, nil)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("%s %s%s → %d, want %d", tc.method, tc.path, tc.query, rec.Code, tc.want)
			}
		})
	}
}

// TestLoopbackHostAndCSRFGuards: with an explicitly loopback-bound server,
// DNS-rebinding Host headers are rejected on every API method, cross-site
// browser writes are rejected by the CSRF layer (Origin / Sec-Fetch-Site),
// while same-origin UI traffic and header-less CLI/curl requests pass.
func TestLoopbackHostAndCSRFGuards(t *testing.T) {
	store, err := service.NewJobStore(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	srv := NewServer(Config{Store: store, BindHost: "127.0.0.1"})
	h := srv.Handler()

	cases := []struct {
		name string
		host string
		want int
	}{
		{"loopback host ok", "127.0.0.1:8080", http.StatusOK},
		{"localhost host ok", "localhost:8080", http.StatusOK},
		{"rebinding host rejected", "evil.example.com:8080", http.StatusForbidden},
		{"rebinding host rejected no port", "evil.example.com", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/api/v1/health", nil)
			req.Host = tc.host
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("GET host=%s → %d, want %d", tc.host, rec.Code, tc.want)
			}
		})
	}

	// CSRF: cross-site browser POST must be blocked with 403, while
	// same-origin and header-less (CLI) POST pass the guard (the endpoint
	// then answers with its own validation error, not 403).
	postCase := func(name, origin, fetchSite string, wantCode int) {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/api/v1/scenarios", strings.NewReader(`{}`))
			req.Host = "127.0.0.1:8080"
			req.Header.Set("Content-Type", "application/json")
			if origin != "" {
				req.Header.Set("Origin", origin)
			}
			if fetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", fetchSite)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if wantCode == 0 {
				if rec.Code == http.StatusForbidden {
					t.Errorf("%s: POST rejected with 403, guard misfired", name)
				}
				return
			}
			if rec.Code != wantCode {
				t.Errorf("%s: POST → %d, want %d", name, rec.Code, wantCode)
			}
		})
	}
	postCase("cross-site origin rejected", "http://evil.example.com", "", http.StatusForbidden)
	postCase("cross-site fetch-site rejected", "", "cross-site", http.StatusForbidden)
	postCase("same-origin passes", "http://127.0.0.1:8080", "", 0)
	postCase("no headers (CLI) passes", "", "", 0)
}

// TestConnTestFieldsEditName: the edit form's fields+edit_name channel builds
// the DSN server-side (blank password recovered from the named data source) —
// verified by the error surface: an unknown edit_name or missing host must
// fail loudly instead of silently falling back to the stored DSN.
func TestConnTestFieldsEditName(t *testing.T) {
	t.Setenv("OWL_MIGRATE_HOME", t.TempDir())
	srv := newTestServer(t)
	srv.dataSourcesDir = t.TempDir()
	srv.dsOnce = sync.Once{}
	srv.mu.Lock()
	srv.cfg = &config.Config{}
	srv.mu.Unlock()

	// fields without host → the builder path runs and rejects
	w := doJSON(t, srv, "POST", "/api/v1/conn/test",
		`{"type":"mysql","fields":{"username":"u","password":"","host":"","port":"","database":"db","extra":""}}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "build dsn") {
		t.Errorf("fields without host = %d %s, want 400 build dsn error", w.Code, w.Body.String())
	}
	// unknown edit_name → recovery fails loudly
	w = doJSON(t, srv, "POST", "/api/v1/conn/test",
		`{"type":"mysql","edit_name":"ghost","fields":{"username":"u","password":"","host":"h1","port":"3306","database":"db","extra":""}}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "data source") {
		t.Errorf("unknown edit_name = %d %s, want 400 data source error", w.Code, w.Body.String())
	}
}
