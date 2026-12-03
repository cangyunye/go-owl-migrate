package serve

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// From this package's test working directory no on-disk docs-site/ exists,
// so the embedded fallback must serve the portal.
func TestDocs_EmbeddedFallback(t *testing.T) {
	srv := NewServer(Config{})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp, err := http.Get(ts.URL + "/docs/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /docs/ status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(strings.ToLower(string(body)), "<html") {
		t.Fatalf("expected HTML portal, got %.80s", body)
	}

	resp2, err := http.Get(ts.URL + "/docs/docs/index.md")
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("GET /docs/docs/index.md status = %d, want 200", resp2.StatusCode)
	}
}

// SPA shell and static assets must tell browsers to revalidate: the embedded
// FS has no Last-Modified/ETag, so without Cache-Control an upgraded binary
// can leave old frontends (auth token handling, download links) running from
// heuristic browser caches.
func TestPagesAndDocsNoCache(t *testing.T) {
	srv := NewServer(Config{})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	for _, path := range []string{"/", "/ui", "/static/js/app.js", "/docs/"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, resp.StatusCode)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("GET %s Cache-Control = %q, want no-cache", path, cc)
		}
	}

	// /api/v1/health is polled by checks and stays outside the asset policy.
	resp, err := http.Get(ts.URL + "/api/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if cc := resp.Header.Get("Cache-Control"); cc != "" {
		t.Errorf("health Cache-Control = %q, want unset", cc)
	}
}
