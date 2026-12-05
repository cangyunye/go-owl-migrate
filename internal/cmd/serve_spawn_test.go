package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cangyunye/go-owl-migrate/internal/server/master"
)

// The worker command line of every job type. An unknown type is refused: it
// used to fall through to migrate and run a migration against whatever the
// config named as target.
func TestExecArgs(t *testing.T) {
	root := t.TempDir()
	jobDir := func(id string) string {
		t.Helper()
		d := filepath.Join(root, id)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		return d
	}
	cmp := jobDir("job-cmp")
	if err := os.WriteFile(filepath.Join(cmp, "diff.db"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// The master files the selection of a sync next to its config.
	filed := func(id string) string {
		d := jobDir(id)
		if err := os.WriteFile(filepath.Join(d, "selection.json"), []byte(`{"tables":[{"table":"S.T","row_ids":[1,2]}]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		return d
	}
	sel6, sel7 := filed("job-6"), filed("job-7")

	// job is the request of the job `id`; its config lies in its own directory.
	job := func(typ, id string) master.SpawnRequest {
		return master.SpawnRequest{JobType: typ, JobID: id, DBPath: "jobs.db", ParentPID: 7, ConfigPath: filepath.Join(root, id, "config.yaml")}
	}
	dbPath := filepath.Join(cmp, "diff.db")

	type testCase struct {
		name    string
		req     master.SpawnRequest
		want    []string
		wantErr string
	}
	var cases []testCase
	expect := func(name string, req master.SpawnRequest, want []string) {
		cases = append(cases, testCase{name: name, req: req, want: want})
	}
	refuse := func(name string, req master.SpawnRequest, wantErr string) {
		cases = append(cases, testCase{name: name, req: req, wantErr: wantErr})
	}
	// cmdline is what the worker is run as: the command, the flags every job
	// gets, then the command's own.
	cmdline := func(req master.SpawnRequest, command []string, own ...string) []string {
		return append(append(append([]string{}, command...),
			"--config", req.ConfigPath, "--progress-db", "jobs.db", "--job-id", req.JobID, "--parent-pid", "7"), own...)
	}

	req := job("migrate", "job-1")
	req.TempDir, req.Resume, req.Mode, req.SkipDDL, req.ContinueOnError = filepath.Join(root, "job-1"), true, "sql-out", true, true
	expect("migrate", req, cmdline(req, []string{"migrate"}, "--temp-dir", req.TempDir, "--resume",
		"--sql-out", filepath.Join(req.TempDir, "insert"), "--skip-ddl", "--continue-on-error"))

	req = job("export", "job-2")
	req.TempDir = filepath.Join(root, "job-2")
	// Export writes into the job's own directory, never another job's.
	expect("export", req, cmdline(req, []string{"export", "data"}, "--output", filepath.Join(req.TempDir, "data")))

	expect("import", job("import", "job-3"), cmdline(job("import", "job-3"), []string{"import"}))

	req = job("diff", "job-4")
	req.TempDir = filepath.Join(root, "job-4")
	expect("diff", req, cmdline(req, []string{"diff"}, "--output", req.TempDir))

	// A resumed compare continues the interrupted run where it lies.
	req = job("diff", "job-5")
	req.TempDir, req.Resume = filepath.Join(root, "job-4"), true
	expect("diff resumed", req, cmdline(req, []string{"diff"}, "--output", req.TempDir, "--resume"))

	req = job("diff-sync", "job-6")
	req.DiffSync = &master.DiffSyncJob{Source: "job-cmp", To: "right", Selection: json.RawMessage(`{"all":true}`)}
	expect("diff-sync", req, cmdline(req, []string{"diff", "sync"}, "--db", dbPath, "--to", "right", "--yes",
		"--rollback-dir", sel6, "--selection", filepath.Join(sel6, "selection.json")))

	req = job("diff-sync", "job-7")
	req.DiffSync = &master.DiffSyncJob{Source: "job-cmp", To: "merge", Selection: json.RawMessage(`{"all":true}`), Conflict: "newer", NewerColumn: "updated_at", AllowDelete: true, SQL: true,
		Batch: 100, OnError: "skip_row", NoRecheck: true, NoBackup: true, DisableConstraints: true, DisableTriggers: true}
	expect("diff-sync with every option", req, cmdline(req, []string{"diff", "sync"}, "--db", dbPath, "--to", "merge", "--yes",
		"--sql-out", filepath.Join(sel7, "sql"), "--selection", filepath.Join(sel7, "selection.json"),
		"--conflict", "newer", "--newer-col", "updated_at", "--allow-delete", "--batch", "100", "--on-error", "skip_row",
		"--no-recheck", "--no-backup", "--disable-constraints", "--disable-triggers"))

	req = job("diff-sync", "job-8")
	req.DiffSync = &master.DiffSyncJob{Source: "job-cmp", To: "left"}
	// Without a selection every stored difference is applied.
	expect("diff-sync without a selection", req, cmdline(req, []string{"diff", "sync"}, "--db", dbPath, "--to", "left", "--yes",
		"--rollback-dir", filepath.Join(root, "job-8")))

	refuse("unknown type is refused", job("nope", "job-9"), `unsupported job type "nope"`)
	refuse("diff-sync needs its job", job("diff-sync", "job-9"), "the compare job is missing")
	req = job("diff-sync", "job-9")
	req.DiffSync = &master.DiffSyncJob{Source: "..", To: "right"}
	refuse("diff-sync source must be a job id", req, "is not a job id")
	req = job("diff-sync", "job-9")
	req.DiffSync = &master.DiffSyncJob{Source: "job-none", To: "right"}
	refuse("diff-sync needs the compare's database", req, "has no diff database")
	req = job("diff-sync", "job-9")
	req.DiffSync = &master.DiffSyncJob{Source: "job-cmp", To: "sideways"}
	refuse("diff-sync destination", req, `invalid destination "sideways"`)
	req = job("diff-sync", "job-9")
	req.DiffSync = &master.DiffSyncJob{Source: "job-cmp", To: "right", OnError: "ignore"}
	refuse("diff-sync on_error", req, `invalid on_error "ignore"`)
	req = job("diff-sync", "job-9")
	req.DiffSync = &master.DiffSyncJob{Source: "job-cmp", To: "right", Selection: json.RawMessage(`{"all":true}`)}
	refuse("diff-sync needs the filed selection", req, "selection file is missing")

	sp := &execSpawner{tempDir: root}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := sp.execArgs(c.req)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(got, " ") != strings.Join(c.want, " ") {
				t.Errorf("args:\n got %q\nwant %q", got, c.want)
			}
		})
	}
}
