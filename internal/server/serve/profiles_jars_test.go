package serve

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/paths"
)

func TestProfilesAndIRSchemaAPI(t *testing.T) {
	t.Setenv("OWL_MIGRATE_HOME", t.TempDir())
	srv := NewServer(Config{})
	h := srv.Handler()

	// 1. List built-in profiles
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/profiles", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /profiles status = %d: %s", rr.Code, rr.Body.String())
	}
	var listResp struct {
		Profiles []profileSummary `json:"profiles"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode profiles: %v", err)
	}
	foundGDB := false
	for _, p := range listResp.Profiles {
		if p.Name == "goldendb-mysql" {
			foundGDB = true
		}
	}
	if !foundGDB {
		t.Fatalf("expected goldendb-mysql in /api/v1/profiles, got %d items", len(listResp.Profiles))
	}

	// 2. Get IR schema cheat sheet
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/profiles/ir-schema", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "TableDef") || !strings.Contains(rr.Body.String(), "SynonymDef") {
		t.Fatalf("GET /profiles/ir-schema failed: %d %s", rr.Code, rr.Body.String())
	}

	// 3. Reject invalid IR field name in PUT /profiles/{name}
	badYAML, _ := json.Marshal(map[string]string{
		"yaml": "name: badtest\nfamily: mysql\nqueries:\n  tables:\n    sql: SELECT 1\n    mapping:\n      nonexistent_field: col1\n",
	})
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("PUT", "/api/v1/profiles/badtest", bytes.NewReader(badYAML)))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid IR field, got %d: %s", rr.Code, rr.Body.String())
	}

	// 4. Save valid custom DB profile with JDBC section
	goodYAML, _ := json.Marshal(map[string]string{
		"yaml": `version: 1
name: customtestdb
display_name: "Custom Test DB"
extends: goldendb-mysql
family: mysql
jdbc:
  driver_class: com.customtest.Driver
  jar_globs: ["customtest-*.jar"]
  url_template: "jdbc:mysql://{host}:{port}/{database}"
  dsn_syntax: mysql-tcp
`,
	})
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("PUT", "/api/v1/profiles/customtestdb", bytes.NewReader(goodYAML)))
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT /profiles/customtestdb failed: %d %s", rr.Code, rr.Body.String())
	}
	defer func() {
		rrDel := httptest.NewRecorder()
		h.ServeHTTP(rrDel, httptest.NewRequest("DELETE", "/api/v1/profiles/customtestdb", nil))
	}()

	// Verify /api/v1/capabilities now lists customtestdb with its driver class & globs!
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/capabilities", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "customtestdb") || !strings.Contains(rr.Body.String(), "com.customtest.Driver") {
		t.Fatalf("GET /capabilities missing customtestdb: %d %s", rr.Code, rr.Body.String())
	}

	// Verify /api/v1/show-query serves single-source-of-truth YAML for goldendb-mysql
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/show-query?dialect=goldendb-mysql&object_type=tables", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "COALESCE(row_format") {
		t.Fatalf("GET /show-query goldendb-mysql unexpected: %d %s", rr.Code, rr.Body.String())
	}
}

func TestAgentJarsUploadValidationAndSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OWL_MIGRATE_HOME", home)
	srv := NewServer(Config{})
	h := srv.Handler()

	// A jars_dir outside the managed directory is refused on the Web surface
	// (it would otherwise let a client retarget uploads/deletes/agent-jar
	// downloads at arbitrary host paths). Custom locations belong in
	// agent.yaml, edited offline.
	jarsDir := filepath.Join(home, "myjars")
	settingsBody, _ := json.Marshal(map[string]string{
		"jars_dir": jarsDir,
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("PUT", "/api/v1/agent/settings", bytes.NewReader(settingsBody)))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("PUT /agent/settings with custom dir = %d, want 403: %s", rr.Code, rr.Body.String())
	}

	// The managed default dir works and upload/delete stay functional.
	managedDir := paths.JarsDir()
	settingsBody, _ = json.Marshal(map[string]string{
		"jars_dir": managedDir,
	})
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("PUT", "/api/v1/agent/settings", bytes.NewReader(settingsBody)))
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT /agent/settings = %d: %s", rr.Code, rr.Body.String())
	}

	upload := func(filename string, content []byte) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", filename)
		_, _ = fw.Write(content)
		_ = mw.Close()
		req := httptest.NewRequest("POST", "/api/v1/agent/jars", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Reject non-.jar extension
	if r := upload("evil.txt", []byte("PK\x03\x04dummy")); r.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for .txt file, got %d", r.Code)
	}
	// Reject non-ZIP magic bytes
	if r := upload("fake.jar", []byte("NOT_A_ZIP_FILE")); r.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid magic header, got %d", r.Code)
	}
	// Accept a structurally valid .jar (the handler now verifies the ZIP
	// central directory, not just the PK magic bytes)
	var jarBuf bytes.Buffer
	zw := zip.NewWriter(&jarBuf)
	_, _ = zw.Create("META-INF/MANIFEST.MF")
	_ = zw.Close()
	if r := upload("goldendb-jdbc-1.0.jar", jarBuf.Bytes()); r.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid jar upload, got %d: %s", r.Code, r.Body.String())
	}
	// A PK-magic header over garbage (truncated upload) is rejected instead of
	// silently committing a broken JAR.
	if r := upload("truncated.jar", []byte("PK\x03\x04valid-zip-bytes")); r.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for non-zip content, got %d", r.Code)
	}

	// List jars and confirm matched_types includes goldendb-oracle
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/agent/jars", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "goldendb-jdbc-1.0.jar") || !strings.Contains(rr.Body.String(), "goldendb-oracle") {
		t.Fatalf("GET /agent/jars unexpected: %d %s", rr.Code, rr.Body.String())
	}

	// Delete jar cleanly
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("DELETE", "/api/v1/agent/jars/goldendb-jdbc-1.0.jar", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("DELETE /agent/jars failed: %d %s", rr.Code, rr.Body.String())
	}
}

func TestDataSourcePersistsChannelAndScenarioPreservesConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("OWL_MIGRATE_HOME", home)
	srv := NewServer(Config{
		DataSourcesDir: filepath.Join(home, "datasources"),
		ConfigPath:     filepath.Join(home, "migrate.yaml"),
	})
	// Preload advanced config onto s.cfg
	srv.cfg.Export.Filters = map[string]string{"APP.T1": "id > 0"}
	srv.cfg.OwlJDBC.Profiles = map[string]config.OwlJDBCProfileSpec{
		"demo": {DriverClass: "com.demo.Driver", JarGlobs: []string{"demo-*.jar"}, Family: "mysql", URLTemplate: "jdbc:mysql://{host}:{port}/{database}"},
	}

	h := srv.Handler()

	// Create datasource with channel=agent & compat_mode=oracle
	dsBody, _ := json.Marshal(map[string]any{
		"name":        "gdb-ora",
		"type":        "goldendb-oracle",
		"schema":      "APP",
		"channel":     "agent",
		"compat_mode": "oracle",
		"dsn":         "oracle://u:p@127.0.0.1:1521/ORCL",
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("POST", "/api/v1/datasources", bytes.NewReader(dsBody)))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"channel":"agent"`) {
		t.Fatalf("POST /datasources unexpected: %d %s", rr.Code, rr.Body.String())
	}

	// Pick datasource returns channel & compat_mode
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("POST", "/api/v1/datasources/gdb-ora/pick", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"channel":"agent"`) || !strings.Contains(rr.Body.String(), `"compat_mode":"oracle"`) {
		t.Fatalf("POST /datasources/pick unexpected: %d %s", rr.Code, rr.Body.String())
	}

	// Build scenario config must preserve existing export.filters & owljdbc.profiles!
	buildBody, _ := json.Marshal(map[string]any{
		"values": map[string]string{
			"metadata_type": "database",
			"source_type":   "goldendb-mysql",
			"source_dsn":    "u:p@tcp(127.0.0.1:3306)/app",
			"source_schema": "app",
			"target_type":   "postgres",
			"target_dsn":    "host=127.0.0.1 port=5432 dbname=app user=pg password=pw sslmode=disable",
			"tables":        "T1",
		},
		"save": false,
	})
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("POST", "/api/v1/scenarios/migrate/build", bytes.NewReader(buildBody)))
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /scenarios/migrate/build = %d: %s", rr.Code, rr.Body.String())
	}
	var buildResp struct {
		YAML string `json:"yaml"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &buildResp); err != nil {
		t.Fatalf("decode build response: %v", err)
	}
	if !strings.Contains(buildResp.YAML, "id > 0") || !strings.Contains(buildResp.YAML, "com.demo.Driver") {
		t.Fatalf("scenario build dropped advanced fields:\n%s", buildResp.YAML)
	}
}
