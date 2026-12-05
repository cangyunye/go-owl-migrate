package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/datasource"
	"github.com/cangyunye/go-owl-migrate/internal/dbconn"
	"github.com/cangyunye/go-owl-migrate/internal/diff"
	"github.com/cangyunye/go-owl-migrate/internal/server/master"
	"github.com/cangyunye/go-owl-migrate/internal/service"
)

// The web side of owl-migrate diff.
//
// A compare is a `diff` worker job; it writes diff.db and its reports into
// its own job directory. A sync is a `diff-sync` worker job that applies the
// stored differences of one finished compare job and records the outcome of
// every row in that same diff.db — the read endpoints below serve one file
// and stay current through both stages. This process never opens the
// compared databases: it reads diff.db, and a statement only ever runs in
// the worker the master spawns.
const (
	diffJobType     = "diff"
	diffSyncJobType = "diff-sync"

	diffDBName          = "diff.db"
	diffSyncRequestFile = "sync_request.json" // what a sync job was started with
	// diffResumeFile, in the directory of a job that continues another one,
	// names that other job: its output stays in the other job's directory.
	diffResumeFile = "diff_resume.json"

	// A selection of individual rows is as large as the client's selection
	// (the master files it for the worker).
	maxDiffSyncBody = 36 << 20
	maxDiffPageRows = 1000
)

// ── starting a compare ──

// diffSide is one end of a comparison as the browser sends it. The DSN may be
// a saved data-source reference, which the server resolves: the browser never
// needs the password.
type diffSide struct {
	Type       string `json:"type"`
	DSN        string `json:"dsn"`
	Schema     string `json:"schema,omitempty"`
	Channel    string `json:"channel,omitempty"`
	CompatMode string `json:"compat_mode,omitempty"`
}

// diffStartRequest starts a compare. A side left out is the active config's:
// the browser only holds masked DSNs and cannot echo them back.
type diffStartRequest struct {
	Left    *diffSide    `json:"left,omitempty"`
	Right   *diffSide    `json:"right,omitempty"`
	Options *diffOptions `json:"options,omitempty"`
}

// diffOptions are the diff section of the configuration as the form sends
// them. A field left out keeps the active config's value.
type diffOptions struct {
	Tables        []string            `json:"tables,omitempty"`
	Keys          map[string][]string `json:"keys,omitempty"`
	SchemaMapping map[string]string   `json:"schema_mapping,omitempty"`
	IgnoreColumns []string            `json:"ignore_columns,omitempty"`
	Filters       map[string]string   `json:"filters,omitempty"`
	BatchSize     int                 `json:"batch_size,omitempty"`
	MaxWorkers    int                 `json:"max_workers,omitempty"`
	// MaxDiffs and Reverify are pointers: 0 and false are values of their own.
	MaxDiffs      *int           `json:"max_diff_rows_per_table,omitempty"`
	ReportFormats []string       `json:"report_formats,omitempty"`
	Snapshot      string         `json:"snapshot,omitempty"`
	Reverify      *bool          `json:"reverify,omitempty"`
	Normalize     *diffNormalize `json:"normalize,omitempty"`
}

type diffNormalize struct {
	TimePrecision  string  `json:"time_precision,omitempty"`
	TrimCharSpaces bool    `json:"trim_char_spaces,omitempty"`
	JSONSemantic   bool    `json:"json_semantic,omitempty"`
	FloatEpsilon   float64 `json:"float_epsilon,omitempty"`
}

var diffTimePrecisions = map[string]bool{"": true, "second": true, "millisecond": true, "microsecond": true, "nanosecond": true}

func (o *diffOptions) validate() error {
	if o == nil {
		return nil
	}
	if o.BatchSize < 0 || o.MaxWorkers < 0 {
		return errors.New("batch_size and max_workers must be positive")
	}
	if o.MaxDiffs != nil && *o.MaxDiffs < 0 {
		return errors.New("max_diff_rows_per_table must be 0 (unlimited) or more")
	}
	for _, f := range o.ReportFormats {
		if !config.ValidDiffReportFormats[strings.ToLower(strings.TrimSpace(f))] {
			return fmt.Errorf("invalid report format %q: choose from json, html, csv, xlsx", f)
		}
	}
	switch strings.ToLower(strings.TrimSpace(o.Snapshot)) {
	case "", "none", "consistent":
	default:
		return fmt.Errorf("invalid snapshot %q: must be none or consistent", o.Snapshot)
	}
	if n := o.Normalize; n != nil {
		if !diffTimePrecisions[strings.ToLower(strings.TrimSpace(n.TimePrecision))] {
			return fmt.Errorf("invalid normalize.time_precision %q: choose from second, millisecond, microsecond, nanosecond", n.TimePrecision)
		}
		if n.FloatEpsilon < 0 {
			return errors.New("normalize.float_epsilon must not be negative")
		}
	}
	return nil
}

// apply writes the given options over the active diff section.
func (o *diffOptions) apply(d *config.DiffConfig) {
	if o == nil {
		return
	}
	if o.Tables != nil {
		d.Tables.Include = o.Tables
	}
	if o.Keys != nil {
		d.Keys = o.Keys
	}
	if o.SchemaMapping != nil {
		d.SchemaMapping = o.SchemaMapping
	}
	if o.IgnoreColumns != nil {
		d.IgnoreColumns = o.IgnoreColumns
	}
	if o.Filters != nil {
		d.Filters = o.Filters
	}
	if o.BatchSize > 0 {
		d.BatchSize = o.BatchSize
	}
	if o.MaxWorkers > 0 {
		d.MaxWorkers = o.MaxWorkers
	}
	if o.MaxDiffs != nil {
		// 0 is a value here too: no cap.
		d.MaxDiffRowsPerTable = o.MaxDiffs
	}
	if o.ReportFormats != nil {
		d.ReportFormats = o.ReportFormats
	}
	if o.Snapshot != "" {
		d.Snapshot = strings.ToLower(strings.TrimSpace(o.Snapshot))
	}
	if o.Reverify != nil {
		d.Reverify = *o.Reverify
	}
	if o.Normalize != nil {
		d.Normalize = config.DiffNormalizeConfig{
			TimePrecision:  strings.ToLower(strings.TrimSpace(o.Normalize.TimePrecision)),
			TrimCharSpaces: o.Normalize.TrimCharSpaces,
			JSONSemantic:   o.Normalize.JSONSemantic,
			FloatEpsilon:   o.Normalize.FloatEpsilon,
		}
	}
}

// handleDiffStart launches the compare worker. ?resume_from=<compare job>
// continues that job where it stopped and ?from=<compare job> starts a new
// compare with the configuration that one ran with.
func (s *Server) handleDiffStart(w http.ResponseWriter, r *http.Request) {
	if s.masterURL == "" {
		writeError(w, http.StatusServiceUnavailable, "master IPC not configured")
		return
	}
	var req diffStartRequest
	if !decodeJSON(w, r, &req, maxBodyBytes) {
		return
	}
	if err := req.Options.validate(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid options: "+err.Error())
		return
	}
	resumeFrom := strings.TrimSpace(r.URL.Query().Get("resume_from"))
	var (
		cfg    *config.Config
		status = http.StatusBadRequest
		err    error
	)
	switch from := strings.TrimSpace(r.URL.Query().Get("from")); {
	case resumeFrom != "":
		// A resumed compare repeats the interrupted one: the plan on disk is
		// what its checkpoint belongs to.
		cfg, status, err = s.jobConfig(resumeFrom, diffJobType)
	case from != "":
		cfg, status, err = s.jobConfig(from, diffJobType)
	default:
		cfg, err = s.diffCompareConfig(&req)
	}
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	cfgMap, err := configToMap(cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "serialize config: "+err.Error())
		return
	}
	extra := map[string]any{}
	if resumeFrom != "" {
		extra["resume_from"] = resumeFrom
	}
	status, body, err := s.submitJob(diffJobType, cfgMap, []config.DBConfig{cfg.Source, cfg.Target}, extra)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	if resumeFrom != "" {
		s.fileRequest(body, diffResumeFile, map[string]string{"resume_from": resumeFrom})
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

// fileRequest records why a started job was started, next to it. A failure
// only costs the record: the job is already running.
func (s *Server) fileRequest(reply []byte, name string, why any) {
	var started struct {
		JobID string `json:"job_id"`
	}
	if json.Unmarshal(reply, &started) != nil || !master.IsJobID(started.JobID) {
		return
	}
	if raw, err := json.Marshal(why); err == nil {
		_ = os.WriteFile(filepath.Join(s.jobArtifactRoot(started.JobID), name), raw, 0o600)
	}
}

// diffCompareConfig is the configuration a new compare runs with: the active
// one, with the two databases and the diff options replaced by the request.
func (s *Server) diffCompareConfig(req *diffStartRequest) (*config.Config, error) {
	s.mu.RLock()
	cfg := *s.cfg
	s.mu.RUnlock()
	var err error
	if cfg.Source, err = s.diffSideConfig(req.Left, cfg.Source); err != nil {
		return nil, fmt.Errorf("the left (基库) database: %w", err)
	}
	if cfg.Target, err = s.diffSideConfig(req.Right, cfg.Target); err != nil {
		return nil, fmt.Errorf("the right database: %w", err)
	}
	req.Options.apply(&cfg.Diff)
	if err := diff.ValidatePair(cfg.Source.Type, cfg.Source.DSN, cfg.Target.Type, cfg.Target.DSN); err != nil {
		return nil, err
	}
	// A compare reads the two databases; a configuration that loads its
	// structure from files describes no tables to compare.
	cfg.Metadata.Type = "database"
	return &cfg, nil
}

// diffSideConfig resolves one end of the comparison. A side the request
// leaves out is the active config's.
func (s *Server) diffSideConfig(given *diffSide, active config.DBConfig) (config.DBConfig, error) {
	if given == nil {
		given = &diffSide{Type: active.Type, DSN: active.DSN, Schema: active.Schema, Channel: active.Channel, CompatMode: active.CompatMode}
		if strings.TrimSpace(given.Type) == "" || strings.TrimSpace(given.DSN) == "" {
			return config.DBConfig{}, errors.New("not configured: pick a saved data source or enter its type and dsn")
		}
	}
	c := config.DBConfig{
		Type:           strings.TrimSpace(given.Type),
		DSN:            strings.TrimSpace(given.DSN),
		Schema:         strings.TrimSpace(given.Schema),
		Channel:        strings.TrimSpace(given.Channel),
		CompatMode:     strings.TrimSpace(given.CompatMode),
		ConnectTimeout: active.ConnectTimeout,
		QueryTimeout:   active.QueryTimeout,
		Pool:           active.Pool,
		Agent:          s.effectiveAgentConfig(),
	}
	if c.Type == "" || c.DSN == "" {
		return c, errors.New("type and dsn are required")
	}
	if isMaskedDSN(c.DSN) {
		return c, errors.New("the dsn is masked: enter it or pick a saved data source")
	}
	if _, known := dbconn.KnownFamily(c.Type); !known {
		return c, fmt.Errorf("unknown database type %q", c.Type)
	}
	isRef := datasource.IsRef(c.DSN)
	dsn, refSchema, refChannel, refCompat, refJars, err := s.resolveDSNRefFull(c.DSN)
	if err != nil {
		return c, fmt.Errorf("data source: %w", err)
	}
	c.DSN = dsn
	if c.Schema == "" {
		c.Schema = refSchema
	}
	// A saved data source carries its own channel; for a database named by
	// its DSN the active config's channel is the user's standing choice.
	if c.Channel == "" {
		switch {
		case refChannel != "":
			c.Channel = refChannel
		case !isRef:
			c.Channel = active.Channel
		}
	}
	if c.CompatMode == "" {
		c.CompatMode = refCompat
	}
	if c.Agent.JarsDir == "" && refJars != "" {
		c.Agent.JarsDir = refJars
	}
	if c.Schema, err = diff.SchemaOf("database", c.Type, c.DSN, c.Schema); err != nil {
		return c, err
	}
	return c, nil
}

// jobConfig is the configuration a job ran with (the master files it next to
// the job's output), with the status its error maps to.
func (s *Server) jobConfig(jobID, wantType string) (*config.Config, int, error) {
	if !master.IsJobID(jobID) {
		return nil, http.StatusBadRequest, fmt.Errorf("%q is not a job id", jobID)
	}
	job, err := s.store.GetJob(jobID)
	if err != nil {
		return nil, http.StatusNotFound, fmt.Errorf("job %s not found", jobID)
	}
	if job.Type != wantType {
		return nil, http.StatusBadRequest, fmt.Errorf("job %s is a %s job, not a %s job", jobID, job.Type, wantType)
	}
	raw, err := os.ReadFile(filepath.Join(s.jobArtifactRoot(jobID), "config.yaml"))
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("job %s has no configuration on disk", jobID)
	}
	var cfg config.Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("the configuration of job %s is unreadable: %w", jobID, err)
	}
	return &cfg, 0, nil
}

// ── reading a compare ──

// diffTable is a table of the report with the sync status of its stored
// differences (absent statuses hold no rows).
type diffTable struct {
	diff.TableSummary
	SyncCounts map[string]int64 `json:"sync_counts"`
}

// diffSyncSummary is one sync job that applied a compare's differences.
type diffSyncSummary struct {
	JobID      string `json:"job_id"`
	Status     string `json:"status"`
	CreatedAt  string `json:"created_at"`
	FinishedAt string `json:"finished_at,omitempty"`
	To         string `json:"to"`
	SQL        bool   `json:"sql"`
}

// diffJobRef names a job that continued a compare.
type diffJobRef struct {
	JobID      string `json:"job_id"`
	Status     string `json:"status"`
	CreatedAt  string `json:"created_at"`
	FinishedAt string `json:"finished_at,omitempty"`
}

// diffReport is what the browse endpoints return: the report, the job it
// belongs to and the sync state of every table.
type diffReport struct {
	Job   *service.Job `json:"job"`
	Ready bool         `json:"ready"` // the job has written its diff.db
	// ResumeOf names the compare job whose database a continuing job writes:
	// its own directory holds none.
	ResumeOf string `json:"resume_of,omitempty"`
	*diff.Report
	Tables   []diffTable       `json:"tables"`
	SyncJobs []diffSyncSummary `json:"sync_jobs"`
	// Continuations are the jobs that resumed this compare, oldest first;
	// they write into this job's database.
	Continuations []diffJobRef `json:"continuations"`
}

func (s *Server) handleDiffReport(w http.ResponseWriter, r *http.Request) {
	job, ok := s.diffCompareJob(w, r)
	if !ok {
		return
	}
	out := diffReport{Job: publicJob(job), SyncJobs: s.diffSyncsOf(job.JobID),
		Tables: []diffTable{}, Continuations: s.diffContinuationsOf(job.JobID)}
	if _, err := os.Stat(s.jobDiffDB(job.JobID)); err != nil {
		// The worker creates the file once it has the plan — unless this job
		// continues another one, whose database it keeps writing.
		if raw, err := os.ReadFile(filepath.Join(s.jobArtifactRoot(job.JobID), diffResumeFile)); err == nil {
			var why struct {
				ResumeFrom string `json:"resume_from"`
			}
			if json.Unmarshal(raw, &why) == nil && master.IsJobID(why.ResumeFrom) {
				out.ResumeOf = why.ResumeFrom
			}
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	store, ok := s.openDiffStore(w, job)
	if !ok {
		return
	}
	defer store.Close()
	ctx := r.Context()
	rep, err := diff.LoadReport(ctx, store)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read the diff database: "+err.Error())
		return
	}
	out.Ready, out.Report = true, rep
	out.Tables = make([]diffTable, len(rep.Tables))
	for i := range rep.Tables {
		counts, err := store.SyncCounts(ctx, rep.Tables[i].TableKey)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "read the diff database: "+err.Error())
			return
		}
		out.Tables[i] = diffTable{TableSummary: rep.Tables[i], SyncCounts: countMap(counts)}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleDiffTable is the drill-down of one table: its outcome, its compared
// columns and its structural differences.
func (s *Server) handleDiffTable(w http.ResponseWriter, r *http.Request) {
	job, ok := s.diffCompareJob(w, r)
	if !ok {
		return
	}
	key := r.URL.Query().Get("table")
	if key == "" {
		writeError(w, http.StatusBadRequest, "table is required")
		return
	}
	store, ok := s.openDiffStore(w, job)
	if !ok {
		return
	}
	defer store.Close()
	ctx := r.Context()
	recs, err := store.ListTables(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read the diff database: "+err.Error())
		return
	}
	summary, found := &diff.TableSummary{}, false
	for i := range recs {
		if recs[i].TableKey == key {
			*summary, found = recs[i].TableSummary, true
			break
		}
	}
	if !found {
		writeError(w, http.StatusNotFound, "table not found in this compare: "+key)
		return
	}
	cols, err := store.ColumnsOf(ctx, key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read the diff database: "+err.Error())
		return
	}
	counts, err := store.SyncCounts(ctx, key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read the diff database: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"table":             summary,
		"key_columns_right": summary.KeyColumnsRight,
		"columns":           cols,
		"sync_counts":       countMap(counts),
	})
}

// handleDiffRows is one page of the stored row differences of a table.
func (s *Server) handleDiffRows(w http.ResponseWriter, r *http.Request) {
	job, ok := s.diffCompareJob(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	key := q.Get("table")
	if key == "" {
		writeError(w, http.StatusBadRequest, "table is required")
		return
	}
	rq := diff.RowQuery{TableKey: key, SyncStatus: q.Get("sync_status"), Q: strings.TrimSpace(q.Get("q"))}
	for _, t := range strings.Split(q.Get("type"), ",") {
		t := diff.DiffType(strings.ToUpper(strings.TrimSpace(t)))
		if t == "" {
			continue
		}
		if !slicesContains(diff.AllDiffTypes, t) {
			writeError(w, http.StatusBadRequest, "invalid type "+string(t)+": choose from ONLY_LEFT, ONLY_RIGHT, MODIFIED")
			return
		}
		rq.Types = append(rq.Types, t)
	}
	if rq.SyncStatus != "" && !validSyncStatus(rq.SyncStatus) {
		writeError(w, http.StatusBadRequest, "invalid sync_status "+rq.SyncStatus+": choose from PENDING, SYNCED, NOOP, SKIPPED, CONFLICT, FAILED")
		return
	}
	var err error
	if rq.Offset, err = queryInt(q, "offset", 0, 0, 1<<30); err != nil {
		writeError(w, http.StatusBadRequest, "invalid offset")
		return
	}
	if rq.Limit, err = queryInt(q, "limit", 100, 1, maxDiffPageRows); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("limit must be 1..%d", maxDiffPageRows))
		return
	}
	store, ok := s.openDiffStore(w, job)
	if !ok {
		return
	}
	defer store.Close()
	rows, total, err := store.QueryRows(r.Context(), rq)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read the diff database: "+err.Error())
		return
	}
	if rows == nil {
		rows = []diff.RowDiff{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows, "total": total, "limit": rq.Limit, "offset": rq.Offset})
}

// handleDiffSyncHistory is the audit trail of the syncs of a compare.
func (s *Server) handleDiffSyncHistory(w http.ResponseWriter, r *http.Request) {
	job, ok := s.diffCompareJob(w, r)
	if !ok {
		return
	}
	limit, err := queryInt(r.URL.Query(), "limit", 200, 1, 5000)
	if err != nil {
		writeError(w, http.StatusBadRequest, "limit must be 1..5000")
		return
	}
	store, ok := s.openDiffStore(w, job)
	if !ok {
		return
	}
	defer store.Close()
	log, err := store.SyncHistory(r.Context(), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read the diff database: "+err.Error())
		return
	}
	if log == nil {
		log = []diff.SyncLog{}
	}
	writeJSON(w, http.StatusOK, log)
}

// handleDiffReportDownload serves a report of a compare; a format the compare
// did not write is exported from diff.db on the spot.
func (s *Server) handleDiffReportDownload(w http.ResponseWriter, r *http.Request) {
	job, ok := s.diffCompareJob(w, r)
	if !ok {
		return
	}
	if isActiveJob(job.Status) {
		writeError(w, http.StatusConflict, "the compare is still running (status: "+job.Status+")")
		return
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	name := diff.ReportFileName(format)
	if name == "" {
		writeError(w, http.StatusBadRequest, "unsupported format "+format+": choose from json, html, csv, xlsx, rows")
		return
	}
	full, ok := s.resolveJobArtifact(job.JobID, name)
	if !ok {
		// Opening would create the file: only a compare that wrote one has
		// anything to export.
		if _, err := os.Stat(s.jobDiffDB(job.JobID)); err != nil {
			writeError(w, http.StatusNotFound, "the compare has no diff database")
			return
		}
		store, err := diff.OpenStore(s.jobDiffDB(job.JobID))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "open the diff database: "+err.Error())
			return
		}
		export := format
		if export == "rows" {
			export = "csv" // the row differences are the second file of the csv export
		}
		_, werr := diff.WriteReport(r.Context(), store, s.jobArtifactRoot(job.JobID), export)
		store.Close()
		if werr != nil {
			writeError(w, http.StatusInternalServerError, "write the report: "+werr.Error())
			return
		}
		if full, ok = s.resolveJobArtifact(job.JobID, name); !ok {
			writeError(w, http.StatusNotFound, "report not found: "+name)
			return
		}
	}
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(filepath.Base(full)))
	http.ServeFile(w, r, full)
}

// ── syncing ──

// diffSyncRequest is what a sync applies and how. It is the body of the
// preview and of the start endpoint, and what is filed for a started job.
type diffSyncRequest struct {
	Source    string             `json:"source"` // the compare job
	To        string             `json:"to"`     // right | left | merge
	Selection diff.SyncSelection `json:"selection"`
	// PendingOnly leaves out what a previous sync already applied (or found
	// identical): a selection of whole tables then plans only the open rows.
	PendingOnly bool   `json:"pending_only,omitempty"`
	Conflict    string `json:"conflict,omitempty"`
	NewerCol    string `json:"newer_column,omitempty"`

	AllowDelete        bool   `json:"allow_delete,omitempty"`
	SQL                bool   `json:"sql,omitempty"`
	Batch              int    `json:"batch,omitempty"`
	OnError            string `json:"on_error,omitempty"`
	NoRecheck          bool   `json:"no_recheck,omitempty"`
	NoBackup           bool   `json:"no_backup,omitempty"`
	DisableConstraints bool   `json:"disable_constraints,omitempty"`
	DisableTriggers    bool   `json:"disable_triggers,omitempty"`
}

// normalize validates the request and fills its defaults.
func (q *diffSyncRequest) normalize() error {
	q.To = strings.ToLower(strings.TrimSpace(q.To))
	switch q.To {
	case "right", "left", "merge":
	default:
		return fmt.Errorf("invalid destination %q: choose right, left or merge", q.To)
	}
	q.Conflict = strings.ToLower(strings.TrimSpace(q.Conflict))
	if q.To != "merge" {
		// Only merge has a policy; the others make one side equal to the other.
		q.Conflict, q.NewerCol = "", ""
	} else {
		switch q.Conflict {
		case "", "left", "right":
		case "newer":
			if strings.TrimSpace(q.NewerCol) == "" {
				return errors.New(`the conflict policy "newer" needs newer_column`)
			}
		default:
			return fmt.Errorf("invalid conflict policy %q: choose left, right or newer", q.Conflict)
		}
	}
	if q.Conflict == "" {
		q.Conflict = diff.ConflictLeft
	}
	q.OnError = strings.ToLower(strings.TrimSpace(q.OnError))
	switch q.OnError {
	case "", "stop", "skip_row":
	default:
		return fmt.Errorf("invalid on_error %q: must be stop or skip_row", q.OnError)
	}
	if q.Batch < 0 {
		return errors.New("batch must be positive")
	}
	q.Selection.PendingOnly = q.Selection.PendingOnly || q.PendingOnly
	if q.Selection.All {
		return nil
	}
	if len(q.Selection.Tables) == 0 {
		return errors.New("the selection is empty: name tables or set all")
	}
	for i := range q.Selection.Tables {
		t := &q.Selection.Tables[i]
		t.Table = strings.TrimSpace(t.Table)
		if t.Table == "" {
			return fmt.Errorf("tables[%d] has no table", i)
		}
		if t.Direction != "" && t.Direction != diff.L2R && t.Direction != diff.R2L {
			return fmt.Errorf("tables[%d]: direction must be l2r or r2l", i)
		}
		for _, id := range t.RowIDs {
			if id <= 0 {
				return fmt.Errorf("tables[%d]: row ids are positive numbers", i)
			}
		}
		for _, ty := range t.Types {
			if !slicesContains(diff.AllDiffTypes, ty) {
				return fmt.Errorf("tables[%d]: invalid difference type %q", i, ty)
			}
		}
	}
	return nil
}

// direction is the engine's name of the destination: the worker's --to says
// which database is written, the engine which way the values travel.
func (q *diffSyncRequest) direction() diff.Direction {
	switch q.To {
	case "left":
		return diff.R2L
	case "merge":
		return diff.Merge
	}
	return diff.L2R
}

// planOf resolves the statements the request comes to; no database is touched.
func (q *diffSyncRequest) planOf(ctx context.Context, store *diff.Store) (*diff.SyncPlan, error) {
	plan, _, err := diff.PlanSync(ctx, &diff.SyncRequest{
		Store: store, Direction: q.direction(), Conflict: q.Conflict, NewerColumn: q.NewerCol,
		Selection: q.Selection, Config: diff.SyncConfig{AllowDelete: q.AllowDelete},
	})
	return plan, err
}

// handleDiffSyncPreview resolves what a sync would do without touching a
// database: the same plan the worker starts from.
func (s *Server) handleDiffSyncPreview(w http.ResponseWriter, r *http.Request) {
	job, ok := s.diffCompareJob(w, r)
	if !ok {
		return
	}
	if isActiveJob(job.Status) {
		writeError(w, http.StatusConflict, "the compare is still running (status: "+job.Status+")")
		return
	}
	var req diffSyncRequest
	if !decodeJSON(w, r, &req, maxDiffSyncBody) {
		return
	}
	req.Source = job.JobID // the path names the compare, not the body
	if err := req.normalize(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	store, ok := s.openDiffStore(w, job)
	if !ok {
		return
	}
	defer store.Close()
	plan, err := req.planOf(r.Context(), store)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	rep, err := diff.LoadReport(r.Context(), store)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read the diff database: "+err.Error())
		return
	}
	// The two identities tell the user which database "right" is.
	writeJSON(w, http.StatusOK, map[string]any{"plan": plan, "to": req.To, "left": rep.Left, "right": rep.Right})
}

// handleDiffSyncStart launches the sync worker. ?resume_from=<sync job>
// repeats the sync that job was started with.
func (s *Server) handleDiffSyncStart(w http.ResponseWriter, r *http.Request) {
	if s.masterURL == "" {
		writeError(w, http.StatusServiceUnavailable, "master IPC not configured")
		return
	}
	var req diffSyncRequest
	if from := strings.TrimSpace(r.URL.Query().Get("resume_from")); from != "" {
		if err := s.readDiffSyncRequest(from, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	} else if !decodeJSON(w, r, &req, maxDiffSyncBody) {
		return
	}
	if err := req.normalize(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if status, err := s.checkDiffSyncSource(&req); err != nil {
		writeError(w, status, err.Error())
		return
	}
	cmp, _ := s.store.GetJob(req.Source)
	store, ok := s.openDiffStore(w, cmp)
	if !ok {
		return
	}
	// The plan is resolved before the worker starts: an unusable selection
	// fails here, with its reason, instead of inside the job.
	plan, err := req.planOf(r.Context(), store)
	store.Close()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if plan.Selected == 0 && plan.SkippedDeletes == 0 {
		writeError(w, http.StatusBadRequest, "nothing to sync: the selection holds no differences left to apply")
		return
	}
	cfg, status, err := s.jobConfig(req.Source, diffJobType)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	// The web form is the whole truth about the safeguards: a diff.sync
	// section the compare was configured with must not switch on what the
	// user did not tick.
	cfg.Diff.Sync = config.DiffSyncConfig{
		AllowDelete: req.AllowDelete, NoRecheck: req.NoRecheck, NoBackup: req.NoBackup, BatchSize: req.Batch,
		OnError: req.OnError, DisableConstraints: req.DisableConstraints, DisableTriggers: req.DisableTriggers,
	}
	cfgMap, err := configToMap(cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "serialize config: "+err.Error())
		return
	}
	// The worker reads the selection from a file: many rows do not fit a
	// command line. The master files what it is given.
	selection, err := json.Marshal(req.Selection)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "serialize the selection: "+err.Error())
		return
	}
	dsJob := master.DiffSyncJob{
		Source: req.Source, To: req.To, Conflict: req.Conflict, NewerColumn: req.NewerCol, Selection: selection,
		AllowDelete: req.AllowDelete, SQL: req.SQL, Batch: req.Batch, OnError: req.OnError,
		NoRecheck: req.NoRecheck, NoBackup: req.NoBackup,
		DisableConstraints: req.DisableConstraints, DisableTriggers: req.DisableTriggers,
	}
	st, body, err := s.submitJob(diffSyncJobType, cfgMap, []config.DBConfig{cfg.Source, cfg.Target}, map[string]any{"diff_sync": dsJob})
	if err != nil {
		writeError(w, st, err.Error())
		return
	}
	// Filed next to the new job: it is what a repeated sync is started from
	// and what the report page lists.
	s.fileRequest(body, diffSyncRequestFile, req)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(st)
	w.Write(body)
}

// checkDiffSyncSource validates the compare a sync applies and that no sync
// is applying it right now.
func (s *Server) checkDiffSyncSource(req *diffSyncRequest) (int, error) {
	req.Source = strings.TrimSpace(req.Source)
	if !master.IsJobID(req.Source) {
		return http.StatusBadRequest, fmt.Errorf("source %q is not a job id", req.Source)
	}
	job, err := s.store.GetJob(req.Source)
	if err != nil {
		return http.StatusNotFound, fmt.Errorf("compare job %s not found", req.Source)
	}
	if job.Type != diffJobType {
		return http.StatusBadRequest, fmt.Errorf("job %s is a %s job, not a compare job", req.Source, job.Type)
	}
	if isActiveJob(job.Status) {
		return http.StatusConflict, fmt.Errorf("the compare job %s is still running", req.Source)
	}
	if other, running := s.runningDiffSyncFor(req.Source); running {
		return http.StatusConflict, fmt.Errorf("sync job %s is applying this compare right now", other)
	}
	if _, err := os.Stat(s.jobDiffDB(req.Source)); err != nil {
		return http.StatusConflict, fmt.Errorf("compare job %s has no diff database", req.Source)
	}
	return 0, nil
}

// readDiffSyncRequest loads what a sync job was started with.
func (s *Server) readDiffSyncRequest(jobID string, req *diffSyncRequest) error {
	job, err := s.store.GetJob(jobID)
	if err != nil {
		return fmt.Errorf("sync job %s not found", jobID)
	}
	if job.Type != diffSyncJobType {
		return fmt.Errorf("job %s is a %s job, not a sync job", jobID, job.Type)
	}
	raw, err := os.ReadFile(filepath.Join(s.jobArtifactRoot(jobID), diffSyncRequestFile))
	if err != nil {
		return fmt.Errorf("sync job %s did not record what it was started with", jobID)
	}
	if err := json.Unmarshal(raw, req); err != nil {
		return fmt.Errorf("the record of sync job %s is unreadable: %w", jobID, err)
	}
	return nil
}

// diffSyncsOf lists the sync jobs that applied a compare, oldest first.
func (s *Server) diffSyncsOf(compareJob string) []diffSyncSummary {
	jobs, err := s.store.ListJobs(200)
	if err != nil {
		return nil
	}
	out := []diffSyncSummary{}
	for i := len(jobs) - 1; i >= 0; i-- {
		j := jobs[i]
		if j.Type != diffSyncJobType {
			continue
		}
		var req diffSyncRequest
		raw, err := os.ReadFile(filepath.Join(s.jobArtifactRoot(j.JobID), diffSyncRequestFile))
		if err != nil || json.Unmarshal(raw, &req) != nil || req.Source != compareJob {
			continue
		}
		out = append(out, diffSyncSummary{
			JobID: j.JobID, Status: j.Status, CreatedAt: j.CreatedAt, FinishedAt: j.FinishedAt, To: req.To, SQL: req.SQL,
		})
	}
	return out
}

// diffContinuationsOf lists the jobs that resumed a compare, oldest first.
func (s *Server) diffContinuationsOf(compareJob string) []diffJobRef {
	jobs, err := s.store.ListJobs(200)
	if err != nil {
		return nil
	}
	out := []diffJobRef{}
	for i := len(jobs) - 1; i >= 0; i-- {
		j := jobs[i]
		if j.Type != diffJobType || j.JobID == compareJob {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.jobArtifactRoot(j.JobID), diffResumeFile))
		var why struct {
			ResumeFrom string `json:"resume_from"`
		}
		if err != nil || json.Unmarshal(raw, &why) != nil || why.ResumeFrom != compareJob {
			continue
		}
		out = append(out, diffJobRef{JobID: j.JobID, Status: j.Status, CreatedAt: j.CreatedAt, FinishedAt: j.FinishedAt})
	}
	return out
}

// runningDiffSyncFor is the sync job applying this compare's differences
// right now, if any.
func (s *Server) runningDiffSyncFor(compareJob string) (string, bool) {
	for _, j := range s.diffSyncsOf(compareJob) {
		if isActiveJob(j.Status) {
			return j.JobID, true
		}
	}
	return "", false
}

// ── helpers ──

func (s *Server) jobDiffDB(jobID string) string {
	return filepath.Join(s.jobArtifactRoot(jobID), diffDBName)
}

// diffCompareJob resolves {job} to a compare job.
func (s *Server) diffCompareJob(w http.ResponseWriter, r *http.Request) (*service.Job, bool) {
	id := r.PathValue("job")
	job, err := s.store.GetJob(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "job not found")
		return nil, false
	}
	if job.Type != diffJobType {
		writeError(w, http.StatusNotFound, "job "+id+" is not a compare job")
		return nil, false
	}
	return job, true
}

// openDiffStore opens the compare's diff.db for reading.
func (s *Server) openDiffStore(w http.ResponseWriter, job *service.Job) (*diff.Store, bool) {
	path := s.jobDiffDB(job.JobID)
	if _, err := os.Stat(path); err != nil {
		writeError(w, http.StatusConflict, "the compare has not written its diff database yet")
		return nil, false
	}
	store, err := diff.OpenStore(path)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "open the diff database: "+err.Error())
		return nil, false
	}
	return store, true
}

func countMap(counts map[diff.SyncStatus]int64) map[string]int64 {
	out := make(map[string]int64, len(counts))
	for st, n := range counts {
		out[string(st)] = n
	}
	return out
}

func isActiveJob(status string) bool {
	return status == "running" || status == "cancelling"
}

// publicJob is a job record without the configuration the worker ran with
// (it holds the decrypted DSNs).
func publicJob(j *service.Job) *service.Job {
	cp := *j
	cp.Config = ""
	return &cp
}

func slicesContains[T comparable](list []T, v T) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func validSyncStatus(st string) bool {
	switch diff.SyncStatus(st) {
	case diff.SyncPending, diff.SyncSynced, diff.SyncNoop, diff.SyncSkipped, diff.SyncConflict, diff.SyncFailed:
		return true
	}
	return false
}

// queryInt reads an integer query parameter; an absent one is def.
func queryInt(q url.Values, name string, def, min, max int) (int, error) {
	raw := strings.TrimSpace(q.Get(name))
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < min || n > max {
		return 0, fmt.Errorf("%s must be %d..%d", name, min, max)
	}
	return n, nil
}
