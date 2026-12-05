package master

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/cangyunye/go-owl-migrate/internal/paths"
	"github.com/cangyunye/go-owl-migrate/internal/service"
)

type SpawnRequest struct {
	JobID           string
	JobType         string
	Mode            string // for migrate: "direct" | "sql-out"
	Resume          bool   // resume from a previous job's checkpoint
	SkipDDL         bool   // skip table creation in target (data-only)
	ContinueOnError bool   // exit 0 even if some tables have errors
	ConfigPath      string
	DBPath          string
	ParentPID       int
	TempDir         string
	// DiffSync is what a job of type "diff-sync" applies; nil for the rest.
	DiffSync *DiffSyncJob
	// Stderr, when set, also receives the worker's stderr so the master can
	// report the worker's own error message instead of only an exit status.
	Stderr io.Writer
}

// DiffSyncJob is what a job of type "diff-sync" applies. The serve layer
// validates it; the master files the selection next to the job config and
// the spawner turns the rest into command flags. A compare (type "diff")
// carries its settings in the job config's diff section and needs none of
// this.
type DiffSyncJob struct {
	// Source is the id of the compare job whose differences are applied.
	Source string `json:"source"`
	// Selection is the JSON of what to apply (a diff.SyncSelection); empty
	// applies every stored difference the direction resolves.
	Selection json.RawMessage `json:"selection,omitempty"`
	// To is where the differences go: right | left | merge.
	To string `json:"to"`
	// Conflict is the merge policy for value differences: left | right |
	// newer (with NewerColumn).
	Conflict    string `json:"conflict,omitempty"`
	NewerColumn string `json:"newer_column,omitempty"`
	// AllowDelete permits DELETE statements; without it deletes are skipped.
	AllowDelete bool `json:"allow_delete"`
	// SQL writes reviewable scripts instead of executing anything.
	SQL bool `json:"sql"`
	// Batch is the number of statements per transaction (0 = the default).
	Batch int `json:"batch,omitempty"`
	// OnError is stop | skip_row (empty = stop).
	OnError string `json:"on_error,omitempty"`
	// NoRecheck, NoBackup, DisableConstraints and DisableTriggers relax the
	// safeguards of the sync; see owl-migrate diff sync.
	NoRecheck          bool `json:"no_recheck"`
	NoBackup           bool `json:"no_backup"`
	DisableConstraints bool `json:"disable_constraints"`
	DisableTriggers    bool `json:"disable_triggers"`
}

// IsJobID reports whether s can name a job directory: a bare name, not a
// path. A sync's source comes from a request and is joined into a path, so
// it must not be able to walk out of the jobs directory.
func IsJobID(s string) bool {
	if s == "" || strings.ContainsAny(s, `/\`) || s == "." || s == ".." {
		return false
	}
	return filepath.Base(s) == s
}

// maxSelectionBytes bounds the selection file a sync job may carry.
const maxSelectionBytes = 32 << 20

// tailBuffer retains only the last max bytes written to it, so capturing a
// worker's stderr cannot grow unbounded over a long-running job. exec.Cmd.Wait
// returns only after its stderr copier is done, so the master reads it after
// the wait function returns.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) tail() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// workerFailureReason prefers the worker's own final stderr line (the CLI
// prints "Error: ..." exactly once) over the bare exit status.
func workerFailureReason(tail string, exitErr error) string {
	fallback := "worker exited: " + exitErr.Error()
	for _, line := range reverseLines(tail) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		line = strings.TrimPrefix(line, "Error: ")
		if len(line) > 500 {
			line = line[:500] + "…"
		}
		return line
	}
	return fallback
}

func reverseLines(s string) []string {
	lines := strings.Split(s, "\n")
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return lines
}

type Spawner interface {
	// Spawn starts a worker and returns its PID plus a wait function that
	// blocks until the worker exits, returning its exit error (if any).
	Spawn(req SpawnRequest) (pid int, wait func() error, err error)
}

type Config struct {
	Store         *service.JobStore
	Spawner       Spawner
	TempDir       string
	DBPath        string
	HeartbeatPath string
}

type StartJobResponse struct {
	JobID     string `json:"job_id"`
	PID       int    `json:"pid"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
}

type Master struct {
	store         *service.JobStore
	spawner       Spawner
	tempDir       string
	dbPath        string
	heartbeatPath string
}

func New(cfg Config) *Master {
	hbPath := cfg.HeartbeatPath
	if hbPath == "" {
		hbPath = paths.HeartbeatPath()
	}
	return &Master{
		store:         cfg.Store,
		spawner:       cfg.Spawner,
		tempDir:       cfg.TempDir,
		dbPath:        cfg.DBPath,
		heartbeatPath: hbPath,
	}
}

func (m *Master) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", m.handleHealth)
	mux.HandleFunc("POST /api/v1/jobs", m.handleStartJob)
	mux.HandleFunc("DELETE /api/v1/jobs/{id}", m.handleCancelJob)
	return mux
}

func (m *Master) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (m *Master) handleStartJob(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Type            string          `json:"type"`
		Mode            string          `json:"mode"`
		Config          json.RawMessage `json:"config"`
		ResumeFrom      string          `json:"resume_from"`
		SkipDDL         bool            `json:"skip_ddl"`
		ContinueOnError bool            `json:"continue_on_error"`
		DiffSync        *DiffSyncJob    `json:"diff_sync"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	if req.Type == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "type is required"})
		return
	}
	if req.Type == "diff-sync" {
		if req.DiffSync == nil || req.DiffSync.Source == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a diff-sync job needs diff_sync.source: the compare job whose differences are applied"})
			return
		}
		if !IsJobID(req.DiffSync.Source) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "diff_sync.source must be a job id"})
			return
		}
	}

	jobID := "job-" + randomHex(8)
	configJSON := string(req.Config)

	if err := m.store.CreateJob(jobID, req.Type, configJSON); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	jobDir := filepath.Join(m.tempDir, jobID)
	os.MkdirAll(jobDir, 0755)

	configPath := filepath.Join(jobDir, "config.yaml")
	if err := writeConfigYAML(req.Config, configPath); err != nil {
		m.store.UpdateJobStatus(jobID, "failed")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "write config: " + err.Error()})
		return
	}
	// The sync worker reads what to apply from a file: a selection of many
	// rows does not fit a command line.
	if req.DiffSync != nil && len(req.DiffSync.Selection) > 0 {
		if len(req.DiffSync.Selection) > maxSelectionBytes {
			m.store.UpdateJobStatus(jobID, "failed")
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "diff_sync.selection is too large"})
			return
		}
		if err := os.WriteFile(filepath.Join(jobDir, "selection.json"), req.DiffSync.Selection, 0o644); err != nil {
			m.store.UpdateJobStatus(jobID, "failed")
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "write selection: " + err.Error()})
			return
		}
	}

	// For resume, the worker reuses the original job's temp dir so it can read
	// the existing migrate_progress.json checkpoint and skip completed tables.
	workerTempDir := jobDir
	resume := false
	if req.ResumeFrom != "" {
		workerTempDir = filepath.Join(m.tempDir, req.ResumeFrom)
		resume = true
	}

	stderr := &tailBuffer{max: 4096}
	pid, wait, err := m.spawner.Spawn(SpawnRequest{
		JobID:           jobID,
		JobType:         req.Type,
		Mode:            req.Mode,
		Resume:          resume,
		SkipDDL:         req.SkipDDL,
		ContinueOnError: req.ContinueOnError,
		ConfigPath:      configPath,
		DBPath:          m.dbPath,
		ParentPID:       os.Getpid(),
		TempDir:         workerTempDir,
		DiffSync:        req.DiffSync,
		Stderr:          stderr,
	})
	if err != nil {
		m.store.UpdateJobStatus(jobID, "failed")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "spawn worker: " + err.Error()})
		return
	}

	m.store.UpdateJobPID(jobID, pid)
	go m.monitorWorker(jobID, wait, stderr)

	writeJSON(w, http.StatusCreated, StartJobResponse{
		JobID:     jobID,
		PID:       pid,
		Status:    "running",
		CreatedAt: time.Now().Format(time.RFC3339),
	})
}

// monitorWorker waits for a worker to exit and finalizes the job status if the
// worker did not set it itself. Workers that report progress (migrate) set
// their own terminal status; this is the safety net for crashes and cancels.
func (m *Master) monitorWorker(jobID string, wait func() error, stderr *tailBuffer) {
	exitErr := wait()

	job, err := m.store.GetJob(jobID)
	if err != nil {
		return
	}
	switch job.Status {
	case "completed", "completed_with_errors", "failed", "cancelled", "interrupted":
		return // worker already finalized
	case "cancelling":
		m.store.UpdateJobStatus(jobID, "cancelled")
		return
	}
	// Still "running": worker exited without reporting. Infer from exit code,
	// preferring the worker's own stderr message over the bare exit status.
	if exitErr != nil {
		m.store.WriteEvent(jobID, "error", "", "", 0, workerFailureReason(stderr.tail(), exitErr))
		m.store.UpdateJobStatus(jobID, "failed")
	} else {
		m.store.UpdateJobStatus(jobID, "completed")
	}
}

func (m *Master) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")

	job, err := m.store.GetJob(jobID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	if job.Status != "running" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("job is %s, not running", job.Status)})
		return
	}

	m.store.UpdateJobStatus(jobID, "cancelling")

	if job.PID > 0 {
		killProcess(job.PID)
	}

	writeJSON(w, http.StatusOK, map[string]string{"job_id": jobID, "status": "cancelling"})
}

func (m *Master) WriteHeartbeat() error {
	content := fmt.Sprintf("%d %d", os.Getpid(), time.Now().Unix())
	return os.WriteFile(m.heartbeatPath, []byte(content), 0644)
}

func (m *Master) HeartbeatPath() string {
	return m.heartbeatPath
}

func writeConfigYAML(rawJSON json.RawMessage, path string) error {
	var m map[string]any
	if err := json.Unmarshal(rawJSON, &m); err != nil {
		return err
	}
	data, err := yaml.Marshal(m)
	if err != nil {
		return err
	}
	// Decrypted DSNs: the worker must read it, nobody else needs to.
	return os.WriteFile(path, data, 0600)
}

// killGrace is how long a cancelled worker gets to finish persisting its
// checkpoint after SIGTERM before SIGKILL. Package var so tests can shorten it.
var killGrace = 5 * time.Second

// killProcess asks the worker to terminate, escalating to SIGKILL after the
// grace period. A signal to an already-exited process fails silently.
func killProcess(pid int) {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return
	}
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		return
	}
	time.AfterFunc(killGrace, func() {
		proc.Signal(syscall.SIGKILL)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)[:n]
}
