package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/dialect"
	"github.com/cangyunye/go-owl-migrate/internal/diff"
	"github.com/cangyunye/go-owl-migrate/internal/service"
)

// diffRig is a server over a temp job directory whose master is a stand-in
// that records every job it is asked to start.
type diffRig struct {
	srv     *Server
	tempDir string

	mu      sync.Mutex
	started []map[string]any
}

func newDiffRig(t *testing.T, active *config.Config) *diffRig {
	t.Helper()
	store, err := service.NewJobStore(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	r := &diffRig{tempDir: filepath.Join(t.TempDir(), "temp")}
	master := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		r.mu.Lock()
		r.started = append(r.started, body)
		r.mu.Unlock()
		// The real master files the job before it answers.
		_ = os.MkdirAll(filepath.Join(r.tempDir, "job-new"), 0o755)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"job_id": "job-new", "pid": 4242, "status": "running"})
	}))
	t.Cleanup(master.Close)
	r.srv = NewServer(Config{Store: store, MasterURL: master.URL, TempDir: r.tempDir,
		DataSourcesDir: filepath.Join(t.TempDir(), "datasources")})
	if active != nil {
		r.srv.cfg = active
	}
	return r
}

// lastStarted is the most recent job the master was asked to start.
func (r *diffRig) lastStarted(t *testing.T) map[string]any {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.started) == 0 {
		t.Fatal("no job was started")
	}
	return r.started[len(r.started)-1]
}

// job files a job with its status and the files its directory holds.
func (r *diffRig) job(t *testing.T, jobID, typ, status string, files map[string]string) {
	t.Helper()
	if err := r.srv.store.CreateJob(jobID, typ, `{"source":{"dsn":"secret@tcp(db)/x"}}`); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.store.UpdateJobStatus(jobID, status); err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		return
	}
	dir := filepath.Join(r.tempDir, jobID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// cmpConfigYAML is the configuration of a compare whose diff.sync section
// allows deletes — a web sync must not inherit that.
const cmpConfigYAML = `metadata: {type: database}
source: {type: sqlite3, dsn: /data/left.db}
target: {type: sqlite3, dsn: /data/right.db}
diff:
  batch_size: 2000
  sync: {allow_delete: true}
`

// finishedCompare files a completed compare job with its configuration and
// its diff.db.
func (r *diffRig) finishedCompare(t *testing.T, jobID string) {
	t.Helper()
	r.job(t, jobID, diffJobType, "completed", map[string]string{"config.yaml": cmpConfigYAML})
	seedDiffDB(t, r.srv.jobDiffDB(jobID))
}

// seedDiffDB writes the diff.db of a finished compare: main.t holds one
// left-only, one right-only and one modified row; main.s is equal.
func seedDiffDB(t *testing.T, path string) {
	t.Helper()
	store, err := diff.OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	err = store.PutTables(ctx, []diff.TableSummary{
		{TableKey: "main.s", LeftTable: "main.s", RightTable: "main.s", Status: diff.StatusEqual,
			KeyColumns: []string{"id"}, KeySource: "primary", LeftRows: 5, RightRows: 5, Matched: 5},
		{TableKey: "main.t", LeftTable: "main.t", RightTable: "main.t", Status: diff.StatusDifferent,
			KeyColumns: []string{"id"}, KeyColumnsRight: []string{"id"}, KeySource: "primary",
			ComparedColumns: []string{"id", "v"}, Columns: []diff.StoredColumn{
				{Left: "id", Right: "id", Base: int(dialect.LBBigInt), Key: 1},
				{Left: "v", Right: "v", Base: int(dialect.LBVarchar)},
			},
			LeftRows: 3, RightRows: 3, Matched: 1, OnlyLeft: 1, OnlyRight: 1, Modified: 1, DiffStored: 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	key := func(id string) string { return `[{"t":"i","v":"` + id + `"}]` }
	err = store.CommitChunk(ctx, "main.t", []diff.RowDiff{
		{DiffType: diff.OnlyLeft, KeyJSON: `{"id":2}`, KeyBind: key("2"), SyncStatus: diff.SyncPending,
			Left: map[string]any{"id": 2, "v": "L2"}},
		{DiffType: diff.OnlyRight, KeyJSON: `{"id":4}`, KeyBind: key("4"), SyncStatus: diff.SyncPending,
			Right: map[string]any{"id": 4, "v": "R4"}},
		{DiffType: diff.Modified, KeyJSON: `{"id":3}`, KeyBind: key("3"), DiffCols: []string{"v"}, SyncStatus: diff.SyncPending,
			Left: map[string]any{"id": 3, "v": "L3"}, Right: map[string]any{"id": 3, "v": "R3"}},
	}, diff.TableStats{LeftRows: 3, RightRows: 3, Matched: 1, OnlyLeft: 1, OnlyRight: 1, Modified: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := diff.FinalizeReport(ctx, store,
		diff.EndpointInfo{Label: "left.db", Type: "sqlite3"},
		diff.EndpointInfo{Label: "right.db", Type: "sqlite3"}, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func getJSON[T any](t *testing.T, srv *Server, path string) (int, T, string) {
	t.Helper()
	w := doGet(t, srv, path)
	var v T
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatalf("GET %s: %v\n%s", path, err, w.Body.String())
		}
	}
	return w.Code, v, w.Body.String()
}

func postFor[T any](t *testing.T, srv *Server, path, body string) (int, T, string) {
	t.Helper()
	w := doJSON(t, srv, http.MethodPost, path, body)
	var v T
	if w.Code < 300 {
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatalf("POST %s: %v\n%s", path, err, w.Body.String())
		}
	}
	return w.Code, v, w.Body.String()
}

// field walks a decoded JSON document down a path of keys; "" when absent.
func field(v any, path ...string) any {
	for _, k := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func text(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

type rowPage struct {
	Rows   []diff.RowDiff `json:"rows"`
	Total  int64          `json:"total"`
	Limit  int            `json:"limit"`
	Offset int            `json:"offset"`
}

type previewResp struct {
	Plan  diff.SyncPlan     `json:"plan"`
	To    string            `json:"to"`
	Left  diff.EndpointInfo `json:"left"`
	Right diff.EndpointInfo `json:"right"`
}

type tableResp struct {
	Table           diff.TableSummary   `json:"table"`
	KeyColumnsRight []string            `json:"key_columns_right"`
	Columns         []diff.StoredColumn `json:"columns"`
	SyncCounts      map[string]int64    `json:"sync_counts"`
}

func TestDiff_Report(t *testing.T) {
	r := newDiffRig(t, nil)
	s := r.srv

	if w := doGet(t, s, "/api/v1/diff/job-none"); w.Code != http.StatusNotFound {
		t.Errorf("unknown job: %d, want 404", w.Code)
	}
	r.job(t, "job-exp", "export", "completed", nil)
	if w := doGet(t, s, "/api/v1/diff/job-exp"); w.Code != http.StatusNotFound {
		t.Errorf("a job that is no compare: %d, want 404", w.Code)
	}

	// A compare still running has no database to read yet.
	r.job(t, "job-run", diffJobType, "running", nil)
	_, rep, _ := getJSON[diffReport](t, s, "/api/v1/diff/job-run")
	if rep.Ready || rep.Job == nil || rep.Job.Status != "running" || rep.Tables == nil {
		t.Fatalf("report before the database exists: %+v", rep)
	}

	r.finishedCompare(t, "job-cmp")
	_, rep, _ = getJSON[diffReport](t, s, "/api/v1/diff/job-cmp")
	if !rep.Ready || rep.Status != "DIFFERENT" || len(rep.Tables) != 2 {
		t.Fatalf("report: ready=%v status=%q tables=%d", rep.Ready, rep.Status, len(rep.Tables))
	}
	// The report order puts the different table first.
	if tab := rep.Tables[0]; tab.TableKey != "main.t" || tab.SyncCounts["PENDING"] != 3 || tab.Modified != 1 {
		t.Errorf("tables[0] = %s, sync counts %v", tab.TableKey, tab.SyncCounts)
	}
	if tab := rep.Tables[1]; tab.TableKey != "main.s" || len(tab.SyncCounts) != 0 {
		t.Errorf("tables[1] = %s, sync counts %v", tab.TableKey, tab.SyncCounts)
	}
	if rep.Left.Label != "left.db" || rep.Right.Label != "right.db" || rep.Totals.OnlyLeftRows != 1 {
		t.Errorf("sides %q / %q, totals %+v", rep.Left.Label, rep.Right.Label, rep.Totals)
	}

	// No job endpoint hands out the configuration the worker ran with.
	for _, path := range []string{"/api/v1/diff/job-cmp", "/api/v1/jobs", "/api/v1/jobs/job-cmp"} {
		if w := doGet(t, s, path); strings.Contains(w.Body.String(), "secret@") {
			t.Errorf("GET %s carries the job configuration", path)
		}
	}
}

func TestDiff_TableAndRows(t *testing.T) {
	r := newDiffRig(t, nil)
	s := r.srv
	r.finishedCompare(t, "job-cmp")

	if w := doGet(t, s, "/api/v1/diff/job-cmp/table"); w.Code != http.StatusBadRequest {
		t.Errorf("table without a key: %d, want 400", w.Code)
	}
	if w := doGet(t, s, "/api/v1/diff/job-cmp/table?table=main.nope"); w.Code != http.StatusNotFound {
		t.Errorf("unknown table: %d, want 404", w.Code)
	}
	_, tab, _ := getJSON[tableResp](t, s, "/api/v1/diff/job-cmp/table?table=main.t")
	if tab.Table.Status != diff.StatusDifferent || len(tab.Columns) != 2 || tab.Columns[0].Key != 1 || tab.Columns[0].Left != "id" {
		t.Errorf("table %s, columns %+v", tab.Table.Status, tab.Columns)
	}
	if len(tab.KeyColumnsRight) != 1 || tab.KeyColumnsRight[0] != "id" || tab.SyncCounts["PENDING"] != 3 {
		t.Errorf("right key %v, sync counts %v", tab.KeyColumnsRight, tab.SyncCounts)
	}

	// Rows: the whole table, then by type, by sync status, by text, by page.
	if w := doGet(t, s, "/api/v1/diff/job-cmp/rows"); w.Code != http.StatusBadRequest {
		t.Errorf("rows without a table: %d, want 400", w.Code)
	}
	_, page, body := getJSON[rowPage](t, s, "/api/v1/diff/job-cmp/rows?table=main.t")
	if page.Total != 3 || len(page.Rows) != 3 || page.Limit != 100 || page.Offset != 0 {
		t.Fatalf("page = %+v", page)
	}
	if strings.Contains(body, "key_bind") {
		t.Error("the rows carry the key bind encoding")
	}
	_, page, _ = getJSON[rowPage](t, s, "/api/v1/diff/job-cmp/rows?table=main.t&type=modified")
	if page.Total != 1 || len(page.Rows) != 1 || page.Rows[0].DiffType != diff.Modified ||
		len(page.Rows[0].DiffCols) != 1 || page.Rows[0].DiffCols[0] != "v" || page.Rows[0].Right["v"] != "R3" {
		t.Fatalf("modified rows = %+v", page)
	}
	modifiedID := page.Rows[0].ID
	_, page, _ = getJSON[rowPage](t, s, "/api/v1/diff/job-cmp/rows?table=main.t&q=R3")
	if page.Total != 1 || page.Rows[0].ID != modifiedID {
		t.Fatalf("search = %+v", page)
	}
	_, page, _ = getJSON[rowPage](t, s, "/api/v1/diff/job-cmp/rows?table=main.t&limit=1&offset=1")
	if page.Total != 3 || len(page.Rows) != 1 || page.Rows[0].ID != 2 || page.Limit != 1 || page.Offset != 1 {
		t.Fatalf("second page = %+v", page)
	}
	_, page, _ = getJSON[rowPage](t, s, "/api/v1/diff/job-cmp/rows?table=main.nope")
	if page.Total != 0 || len(page.Rows) != 0 {
		t.Fatalf("a table without differences = %+v", page)
	}

	for _, qs := range []string{"type=NOPE", "sync_status=WHY", "limit=0", "limit=5000", "limit=x", "offset=-1"} {
		if w := doGet(t, s, "/api/v1/diff/job-cmp/rows?table=main.t&"+qs); w.Code != http.StatusBadRequest {
			t.Errorf("rows?%s: %d, want 400", qs, w.Code)
		}
	}

	// A sync marks one row; the filters and the history see it.
	store, err := diff.OpenStore(s.jobDiffDB("job-cmp"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetSync(context.Background(), modifiedID, diff.SyncSynced, "l2r", "", "UPDATE"); err != nil {
		t.Fatal(err)
	}
	store.Close()
	_, page, _ = getJSON[rowPage](t, s, "/api/v1/diff/job-cmp/rows?table=main.t&sync_status=SYNCED")
	if page.Total != 1 || page.Rows[0].SyncDirection != "l2r" {
		t.Fatalf("synced rows = %+v", page)
	}
	_, rep, _ := getJSON[diffReport](t, s, "/api/v1/diff/job-cmp")
	if rep.Tables[0].SyncCounts["SYNCED"] != 1 || rep.Tables[0].SyncCounts["PENDING"] != 2 {
		t.Errorf("sync counts after a sync = %v", rep.Tables[0].SyncCounts)
	}
	_, hist, _ := getJSON[[]diff.SyncLog](t, s, "/api/v1/diff/job-cmp/sync/history")
	if len(hist) != 1 || hist[0].Action != "SYNCED" || hist[0].RowID != modifiedID {
		t.Errorf("history = %+v", hist)
	}

	// Nothing to read while the compare has not written its database.
	r.job(t, "job-run", diffJobType, "running", nil)
	for _, path := range []string{"/api/v1/diff/job-run/table?table=main.t", "/api/v1/diff/job-run/rows?table=main.t", "/api/v1/diff/job-run/sync/history"} {
		if w := doGet(t, s, path); w.Code != http.StatusConflict {
			t.Errorf("GET %s: %d, want 409", path, w.Code)
		}
	}
}

func TestDiff_SyncPreview(t *testing.T) {
	r := newDiffRig(t, nil)
	s := r.srv
	r.finishedCompare(t, "job-cmp")
	const path = "/api/v1/diff/job-cmp/sync/preview"

	// Right becomes equal to left: one insert, one update, and a delete the
	// default refuses.
	code, pv, body := postFor[previewResp](t, s, path, `{"to":"right","selection":{"all":true}}`)
	if code != http.StatusOK {
		t.Fatalf("preview: %d %s", code, body)
	}
	if got := pv.Plan.SyncTotals; got != (diff.SyncTotals{Selected: 2, Inserts: 1, Updates: 1, SkippedDeletes: 1}) {
		t.Errorf("plan without allow_delete = %+v", got)
	}
	if pv.To != "right" || pv.Left.Label != "left.db" || pv.Right.Label != "right.db" {
		t.Errorf("preview sides: to=%s left=%q right=%q", pv.To, pv.Left.Label, pv.Right.Label)
	}
	_, pv, _ = postFor[previewResp](t, s, path, `{"to":"right","selection":{"all":true},"allow_delete":true}`)
	if got := pv.Plan.SyncTotals; got != (diff.SyncTotals{Selected: 3, Inserts: 1, Updates: 1, Deletes: 1}) {
		t.Errorf("plan with allow_delete = %+v", got)
	}
	// Left becomes equal to right: the mirror image.
	_, pv, _ = postFor[previewResp](t, s, path, `{"to":"left","selection":{"all":true}}`)
	if got := pv.Plan.SyncTotals; got != (diff.SyncTotals{Selected: 2, Inserts: 1, Updates: 1, SkippedDeletes: 1}) {
		t.Errorf("plan to the left = %+v", got)
	}
	// A single row.
	_, page, _ := getJSON[rowPage](t, s, "/api/v1/diff/job-cmp/rows?table=main.t&type=ONLY_LEFT")
	if len(page.Rows) != 1 {
		t.Fatalf("left-only rows = %+v", page)
	}
	_, pv, _ = postFor[previewResp](t, s, path,
		fmt.Sprintf(`{"to":"right","selection":{"tables":[{"table":"main.t","row_ids":[%d]}]}}`, page.Rows[0].ID))
	if got := pv.Plan.SyncTotals; got != (diff.SyncTotals{Selected: 1, Inserts: 1}) {
		t.Errorf("plan of one row = %+v", got)
	}
	// Mixed: the modified row to the left, on the request's own direction.
	_, pv, _ = postFor[previewResp](t, s, path, `{"to":"right","selection":{"tables":[{"table":"main.t","types":["MODIFIED"],"direction":"r2l"}]}}`)
	if got := pv.Plan.SyncTotals; got != (diff.SyncTotals{Selected: 1, Updates: 1}) || len(pv.Plan.Tables) != 1 || pv.Plan.Tables[0].Direction != diff.R2L {
		t.Errorf("plan of the mixed selection = %+v %+v", got, pv.Plan.Tables)
	}
	// Merge inserts what each side is missing and never deletes.
	_, pv, _ = postFor[previewResp](t, s, path, `{"to":"merge","selection":{"all":true}}`)
	if got := pv.Plan.SyncTotals; got != (diff.SyncTotals{Selected: 3, Inserts: 2, Updates: 1}) {
		t.Errorf("merge plan = %+v", got)
	}

	// Once a row is applied, pending_only leaves it out of a whole-table plan.
	store, err := diff.OpenStore(s.jobDiffDB("job-cmp"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetSync(context.Background(), page.Rows[0].ID, diff.SyncSynced, "l2r", "", "INSERT"); err != nil {
		t.Fatal(err)
	}
	store.Close()
	_, pv, _ = postFor[previewResp](t, s, path, `{"to":"right","selection":{"all":true},"allow_delete":true}`)
	if got := pv.Plan.SyncTotals; got.Selected != 3 {
		t.Errorf("a plain plan counts the finished row again: %+v", got)
	}
	_, pv, _ = postFor[previewResp](t, s, path, `{"to":"right","selection":{"all":true},"pending_only":true,"allow_delete":true}`)
	if got := pv.Plan.SyncTotals; got != (diff.SyncTotals{Selected: 2, Updates: 1, Deletes: 1}) {
		t.Errorf("pending_only plan = %+v", got)
	}
	// The switch is accepted on the request as well as inside the selection.
	_, pv, _ = postFor[previewResp](t, s, path, `{"to":"right","selection":{"all":true},"pending_only":true,"allow_delete":true}`)
	if got := pv.Plan.SyncTotals; got.Selected != 2 {
		t.Errorf("pending_only on the request = %+v", got)
	}

	for name, body := range map[string]string{
		"destination":      `{"to":"sideways","selection":{"all":true}}`,
		"no destination":   `{"selection":{"all":true}}`,
		"empty selection":  `{"to":"right","selection":{}}`,
		"blank table":      `{"to":"right","selection":{"tables":[{"table":" "}]}}`,
		"bad type":         `{"to":"right","selection":{"tables":[{"table":"main.t","types":["NOPE"]}]}}`,
		"bad row id":       `{"to":"right","selection":{"tables":[{"table":"main.t","row_ids":[0]}]}}`,
		"bad direction":    `{"to":"right","selection":{"tables":[{"table":"main.t","direction":"up"}]}}`,
		"newer w/o column": `{"to":"merge","conflict":"newer","selection":{"all":true}}`,
		"bad policy":       `{"to":"merge","conflict":"oldest","selection":{"all":true}}`,
		"bad on_error":     `{"to":"right","selection":{"all":true},"on_error":"ignore"}`,
	} {
		if code, _, _ := postFor[previewResp](t, s, path, body); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, code)
		}
	}

	// A table the compare did not finish says so.
	if err := os.Remove(s.jobDiffDB("job-cmp")); err != nil {
		t.Fatal(err)
	}
	r.job(t, "job-part", diffJobType, "completed", map[string]string{"config.yaml": cmpConfigYAML})
	seedDiffDB(t, s.jobDiffDB("job-part"))
	store, err = diff.OpenStore(s.jobDiffDB("job-part"))
	if err != nil {
		t.Fatal(err)
	}
	tables, err := store.ListTables(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for i := range tables {
		if tables[i].TableKey == "main.t" {
			interrupted := tables[i].TableSummary
			interrupted.Status = diff.StatusInterrupted
			if err := store.UpdateTable(context.Background(), &interrupted); err != nil {
				t.Fatal(err)
			}
		}
	}
	store.Close()
	_, pv, _ = postFor[previewResp](t, s, "/api/v1/diff/job-part/sync/preview", `{"to":"right","selection":{"all":true}}`)
	if len(pv.Plan.Tables) != 1 || len(pv.Plan.Tables[0].Notices) == 0 || !strings.Contains(pv.Plan.Tables[0].Notices[len(pv.Plan.Tables[0].Notices)-1], "did not finish") {
		t.Errorf("an unfinished table must carry a notice: %+v", pv.Plan.Tables)
	}

	// No plan while the compare runs.
	r.job(t, "job-run", diffJobType, "running", map[string]string{"config.yaml": cmpConfigYAML})
	seedDiffDB(t, s.jobDiffDB("job-run"))
	if code, _, _ := postFor[previewResp](t, s, "/api/v1/diff/job-run/sync/preview", `{"to":"right","selection":{"all":true}}`); code != http.StatusConflict {
		t.Errorf("preview of a running compare: %d, want 409", code)
	}
}

func TestDiff_StartCompare(t *testing.T) {
	active := &config.Config{
		Source: config.DBConfig{Type: "sqlite3", DSN: "/active/left.db", Schema: "main"},
		Target: config.DBConfig{Type: "sqlite3", DSN: "/active/right.db"},
	}
	r := newDiffRig(t, active)
	s := r.srv

	// Without a body the compare runs against the two configured databases.
	code, started, body := postFor[map[string]any](t, s, "/api/v1/diff", `{}`)
	if code != http.StatusCreated || started["job_id"] != "job-new" {
		t.Fatalf("start: %d %s", code, body)
	}
	sent := r.lastStarted(t)
	if sent["type"] != "diff" {
		t.Errorf("job type = %v", sent["type"])
	}
	if got := text(field(sent, "config", "source", "dsn")); got != "/active/left.db" {
		t.Errorf("source dsn = %q", got)
	}
	if got := text(field(sent, "config", "target", "dsn")); got != "/active/right.db" {
		t.Errorf("target dsn = %q", got)
	}
	if got := text(field(sent, "config", "source", "schema")); got != "main" {
		t.Errorf("source schema = %q", got)
	}
	if got := text(field(sent, "config", "metadata", "type")); got != "database" {
		t.Errorf("metadata.type = %q, want database", got)
	}
	if _, has := sent["resume_from"]; has {
		t.Error("a fresh compare must not resume anything")
	}

	// The options land in the diff section; 0 is a value of its own.
	_, _, _ = postFor[map[string]any](t, s, "/api/v1/diff", `{"options":{
		"tables":["main.*"],"batch_size":500,"max_diff_rows_per_table":0,"max_workers":8,
		"report_formats":["html"],"reverify":true,"snapshot":"consistent",
		"normalize":{"time_precision":"millisecond","trim_char_spaces":true}}}`)
	sent = r.lastStarted(t)
	for path, want := range map[string]string{
		"tables.include":             "[main.*]",
		"batch_size":                 "500",
		"max_diff_rows_per_table":    "0",
		"max_workers":                "8",
		"report_formats":             "[html]",
		"reverify":                   "true",
		"snapshot":                   "consistent",
		"normalize.time_precision":   "millisecond",
		"normalize.trim_char_spaces": "true",
	} {
		if got := text(field(sent, append([]string{"config", "diff"}, strings.Split(path, ".")...)...)); got != want {
			t.Errorf("diff.%s = %q, want %q", path, got, want)
		}
	}

	// A side may be a saved data source: the server resolves it.
	if w := doJSON(t, s, http.MethodPost, "/api/v1/datasources",
		`{"name":"alpha","type":"sqlite3","schema":"main","dsn":"/data/alpha.db"}`); w.Code != http.StatusOK {
		t.Fatalf("save data source: %d %s", w.Code, w.Body.String())
	}
	_, _, _ = postFor[map[string]any](t, s, "/api/v1/diff", `{"left":{"type":"sqlite3","dsn":"datasource:alpha"}}`)
	sent = r.lastStarted(t)
	if got := text(field(sent, "config", "source", "dsn")); got != "/data/alpha.db" {
		t.Errorf("a data-source reference must be resolved, got %q", got)
	}
	if got := text(field(sent, "config", "source", "schema")); got != "main" {
		t.Errorf("the data source's schema must fill in, got %q", got)
	}
	if got := text(field(sent, "config", "target", "dsn")); got != "/active/right.db" {
		t.Errorf("the right side was not sent and must stay the active one, got %q", got)
	}

	// A resumed compare runs again with the configuration of the job it
	// continues, not with the active one.
	r.job(t, "job-old", diffJobType, "interrupted", map[string]string{"config.yaml": cmpConfigYAML})
	_, _, _ = postFor[map[string]any](t, s, "/api/v1/diff?resume_from=job-old", `{}`)
	sent = r.lastStarted(t)
	if sent["resume_from"] != "job-old" {
		t.Errorf("resume_from = %v", sent["resume_from"])
	}
	if got := text(field(sent, "config", "source", "dsn")); got != "/data/left.db" {
		t.Errorf("a resumed compare must run with its own configuration, got %q", got)
	}
	if code, _, _ := postFor[map[string]any](t, s, "/api/v1/diff?resume_from=job-none", `{}`); code != http.StatusNotFound {
		t.Errorf("resume of an unknown job: %d, want 404", code)
	}

	// A new compare with the configuration of an earlier one is not a resume.
	_, _, _ = postFor[map[string]any](t, s, "/api/v1/diff?from=job-old", `{}`)
	sent = r.lastStarted(t)
	if _, has := sent["resume_from"]; has {
		t.Errorf("?from must start a fresh compare, got resume_from %v", sent["resume_from"])
	}
	if got := text(field(sent, "config", "source", "dsn")); got != "/data/left.db" {
		t.Errorf("?from must reuse the configuration, got source %q", got)
	}
	// The job records which compare it continues, for its own report page.
	_ = os.Remove(filepath.Join(r.tempDir, "job-new", diffResumeFile))
	_, _, _ = postFor[map[string]any](t, s, "/api/v1/diff?resume_from=job-old", `{}`)
	r.job(t, "job-cont", diffJobType, "running", map[string]string{diffResumeFile: `{"resume_from":"job-old"}`})
	code, rep, _ := getJSON[diffReport](t, s, "/api/v1/diff/job-cont")
	if code != http.StatusOK || rep.Ready || rep.ResumeOf != "job-old" {
		t.Errorf("report of a continuing job: %d ready=%v resume_of=%q", code, rep.Ready, rep.ResumeOf)
	}
	// …and the continued compare lists it among the jobs that resumed it.
	_, rep, _ = getJSON[diffReport](t, s, "/api/v1/diff/job-old")
	if len(rep.Continuations) != 1 || rep.Continuations[0].JobID != "job-cont" || rep.Continuations[0].Status != "running" {
		t.Errorf("continuations of the compare = %+v", rep.Continuations)
	}

	for name, body := range map[string]string{
		"masked dsn":    `{"left":{"type":"sqlite3","dsn":"user:******@/x"}}`,
		"unknown type":  `{"left":{"type":"nope","dsn":"x"}}`,
		"no dsn":        `{"left":{"type":"sqlite3"}}`,
		"families":      `{"left":{"type":"mysql","dsn":"root:pw@tcp(127.0.0.1:3306)/a"},"right":{"type":"postgres","dsn":"postgres://u:p@127.0.0.1/b"}}`,
		"report format": `{"options":{"report_formats":["pdf"]}}`,
		"negative cap":  `{"options":{"max_diff_rows_per_table":-1}}`,
		"snapshot":      `{"options":{"snapshot":"snapshot"}}`,
		"precision":     `{"options":{"normalize":{"time_precision":"hour"}}}`,
	} {
		if code, _, body := postFor[map[string]any](t, s, "/api/v1/diff", body); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400 (%s)", name, code, body)
		}
	}

	// Without a configured database and without a side in the request there
	// is nothing to compare.
	bare := newDiffRig(t, nil)
	if code, _, _ := postFor[map[string]any](t, bare.srv, "/api/v1/diff", `{}`); code != http.StatusBadRequest {
		t.Errorf("start without any database: %d, want 400", code)
	}
}

func TestDiff_SyncStart(t *testing.T) {
	r := newDiffRig(t, nil)
	s := r.srv
	r.finishedCompare(t, "job-cmp")

	// The request decides the safeguards; the compare's own diff.sync section
	// (allow_delete: true) does not reach the worker.
	code, started, body := postFor[map[string]any](t, s, "/api/v1/diff-sync",
		`{"source":"job-cmp","to":"right","selection":{"all":true},"batch":100,"on_error":"skip_row","no_backup":true}`)
	if code != http.StatusCreated || started["job_id"] != "job-new" {
		t.Fatalf("start: %d %s", code, body)
	}
	sent := r.lastStarted(t)
	if sent["type"] != "diff-sync" {
		t.Errorf("job type = %v", sent["type"])
	}
	for path, want := range map[string]string{
		"source": "job-cmp", "to": "right", "batch": "100", "on_error": "skip_row", "no_backup": "true",
		"allow_delete": "false", "sql": "false", "conflict": "left",
	} {
		if got := text(field(sent, append([]string{"diff_sync"}, path)...)); got != want {
			t.Errorf("diff_sync.%s = %q, want %q", path, got, want)
		}
	}
	if got := fmt.Sprint(field(sent, "diff_sync", "selection")); got != "map[all:true]" {
		t.Errorf("diff_sync.selection = %s", got)
	}
	if got := text(field(sent, "config", "source", "dsn")); got != "/data/left.db" {
		t.Errorf("the sync runs with the compare's configuration, got source %q", got)
	}
	for path, want := range map[string]string{
		"batch_size": "100", "on_error": "skip_row", "no_backup": "true", "allow_delete": "",
	} {
		if got := text(field(sent, "config", "diff", "sync", path)); got != want {
			t.Errorf("config.diff.sync.%s = %q, want %q", path, got, want)
		}
	}
	// What the job was started with is filed with it.
	raw, err := os.ReadFile(filepath.Join(r.tempDir, "job-new", diffSyncRequestFile))
	if err != nil || !strings.Contains(string(raw), `"to":"right"`) {
		t.Errorf("the sync request on disk: %v %s", err, raw)
	}

	// The report lists the syncs of a compare.
	_, rep, _ := getJSON[diffReport](t, s, "/api/v1/diff/job-cmp")
	if len(rep.SyncJobs) != 0 {
		t.Errorf("an unrecorded job is listed: %+v", rep.SyncJobs)
	}
	r.job(t, "job-new", diffSyncJobType, "completed", nil)
	_, rep, _ = getJSON[diffReport](t, s, "/api/v1/diff/job-cmp")
	if len(rep.SyncJobs) != 1 || rep.SyncJobs[0].JobID != "job-new" || rep.SyncJobs[0].To != "right" || rep.SyncJobs[0].SQL {
		t.Errorf("sync jobs of the compare = %+v", rep.SyncJobs)
	}

	// One sync at a time per compare.
	r.job(t, "job-sync-run", diffSyncJobType, "running", map[string]string{diffSyncRequestFile: `{"source":"job-cmp","to":"right","selection":{"all":true}}`})
	if code, _, _ := postFor[map[string]any](t, s, "/api/v1/diff-sync", `{"source":"job-cmp","to":"right","selection":{"all":true}}`); code != http.StatusConflict {
		t.Errorf("a second sync over a running one: %d, want 409", code)
	}
	if err := s.store.UpdateJobStatus("job-sync-run", "completed"); err != nil {
		t.Fatal(err)
	}

	// A resumed sync repeats what its job was started with.
	r.job(t, "job-sync-old", diffSyncJobType, "failed", map[string]string{diffSyncRequestFile: `{"source":"job-cmp","to":"left","selection":{"tables":[{"table":"main.t","types":["MODIFIED"]}]}}`})
	if code, _, body := postFor[map[string]any](t, s, "/api/v1/diff-sync?resume_from=job-sync-old", `{}`); code != http.StatusCreated {
		t.Fatalf("resume: %d %s", code, body)
	}
	sent = r.lastStarted(t)
	if got := text(field(sent, "diff_sync", "to")); got != "left" {
		t.Errorf("a resumed sync must repeat its destination, got %q", got)
	}
	if got := text(field(sent, "diff_sync", "selection", "tables")); got != "[map[table:main.t types:[MODIFIED]]]" {
		t.Errorf("a resumed sync must repeat its selection, got %s", got)
	}
	if code, _, _ := postFor[map[string]any](t, s, "/api/v1/diff-sync?resume_from=job-none", `{}`); code != http.StatusBadRequest {
		t.Errorf("resume of an unknown sync: %d, want 400", code)
	}

	r.job(t, "job-exp", "export", "completed", nil)
	r.job(t, "job-run", diffJobType, "running", nil)
	for name, q := range map[string]struct {
		code int
		body string
	}{
		"unknown compare": {http.StatusNotFound, `{"source":"job-none","to":"right","selection":{"all":true}}`},
		"not a job id":    {http.StatusBadRequest, `{"source":"../job-cmp","to":"right","selection":{"all":true}}`},
		"not a compare":   {http.StatusBadRequest, `{"source":"job-exp","to":"right","selection":{"all":true}}`},
		"running compare": {http.StatusConflict, `{"source":"job-run","to":"right","selection":{"all":true}}`},
		"nothing left":    {http.StatusBadRequest, `{"source":"job-cmp","to":"right","selection":{"tables":[{"table":"main.s"}]}}`},
		"unknown table":   {http.StatusBadRequest, `{"source":"job-cmp","to":"right","selection":{"tables":[{"table":"main.nope"}]}}`},
		"empty selection": {http.StatusBadRequest, `{"source":"job-cmp","to":"right","selection":{}}`},
		"bad destination": {http.StatusBadRequest, `{"source":"job-cmp","to":"sideways","selection":{"all":true}}`},
		"nothing at all":  {http.StatusBadRequest, `{}`},
	} {
		if code, _, body := postFor[map[string]any](t, s, "/api/v1/diff-sync", q.body); code != q.code {
			t.Errorf("%s: %d, want %d (%s)", name, code, q.code, body)
		}
	}
}

func TestDiff_ReportDownload(t *testing.T) {
	r := newDiffRig(t, nil)
	s := r.srv
	r.finishedCompare(t, "job-cmp")
	const path = "/api/v1/diff/job-cmp/report/download"

	// A format the compare did not write is exported on the spot.
	w := doGet(t, s, path+"?format=csv")
	if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Content-Disposition"), "diff_summary.csv") || w.Body.Len() == 0 {
		t.Fatalf("csv: %d %q %d bytes", w.Code, w.Header().Get("Content-Disposition"), w.Body.Len())
	}
	if _, err := os.Stat(filepath.Join(r.tempDir, "job-cmp", "diff_summary.csv")); err != nil {
		t.Errorf("the exported report is not filed with the job: %v", err)
	}
	w = doGet(t, s, path+"?format=rows")
	if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Content-Disposition"), "diff_rows.csv") {
		t.Fatalf("rows: %d %q", w.Code, w.Header().Get("Content-Disposition"))
	}
	w = doGet(t, s, path+"?format=xlsx")
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), "PK") {
		t.Fatalf("xlsx: %d", w.Code)
	}
	for _, format := range []string{"pdf", "../config", "yaml"} {
		if w := doGet(t, s, path+"?format="+format); w.Code != http.StatusBadRequest {
			t.Errorf("format %s: %d, want 400", format, w.Code)
		}
	}

	// Never the configuration, never a half-written report.
	r.job(t, "job-run", diffJobType, "running", map[string]string{"config.yaml": cmpConfigYAML})
	if w := doGet(t, s, "/api/v1/diff/job-run/report/download?format=json"); w.Code != http.StatusConflict {
		t.Errorf("download of a running compare: %d, want 409", w.Code)
	}
	r.job(t, "job-empty", diffJobType, "failed", map[string]string{"config.yaml": cmpConfigYAML})
	if w := doGet(t, s, "/api/v1/diff/job-empty/report/download?format=json"); w.Code != http.StatusNotFound {
		t.Errorf("download without a diff database: %d, want 404", w.Code)
	}
	// Opening the database for the export must not have created one.
	if _, err := os.Stat(s.jobDiffDB("job-empty")); err == nil {
		t.Error("a diff database was created for a job that never compared")
	}
}
