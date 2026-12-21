package cmd

import (
	"errors"
	"strings"
	"testing"

	"github.com/cangyunye/go-owl-migrate/internal/transfer/exporter"
)

// export data used to exit 0 whatever the per-table results were.
func TestExportFailure(t *testing.T) {
	if err := exportFailure([]exporter.TableResult{
		{Schema: "S", Table: "A", Rows: 3},
		{Schema: "S", Table: "B"},
	}); err != nil {
		t.Errorf("all tables exported: %v", err)
	}
	if err := exportFailure(nil); err != nil {
		t.Errorf("no tables: %v", err)
	}
	err := exportFailure([]exporter.TableResult{
		{Schema: "S", Table: "A", Rows: 3},
		{Schema: "S", Table: "B", Error: errors.New("ORA-01796")},
		{Schema: "T", Table: "C", Rows: 100, Error: errors.New("ORA-01796")},
	})
	if err == nil || !strings.Contains(err.Error(), "2 of 3 table(s) failed to export: S.B, T.C") {
		t.Errorf("failed tables = %v", err)
	}
}

// A table whose export failed has no complete CSV (a failed table leaves no
// file behind): it is exported again on --resume, and never imported from
// until that succeeds. An export that succeeded is never redone, even when
// its import failed afterwards — that CSV is complete.
func TestExportFailedCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name       string
		exported   bool
		imported   bool
		status     string
		wantFail   bool
		wantReused bool
	}{
		{"never exported", false, false, "", false, false},
		{"exported, not imported yet", true, false, "", false, true},
		{"export failed", true, false, "FAIL", true, false},
		{"export ok, import failed: the CSV is complete", true, true, "FAIL", false, true},
		{"imported", true, true, "SUCCESS", false, true},
	} {
		st := tableCheckpoint{Exported: tc.exported, Imported: tc.imported, Status: tc.status}
		if got := exportFailed(st); got != tc.wantFail {
			t.Errorf("%s: exportFailed = %v, want %v", tc.name, got, tc.wantFail)
		}
		// A table that is being exported again this run is a fresh result —
		// it must not be reported from the old state as "already exported".
		if got := previouslyExported(st); got != tc.wantReused {
			t.Errorf("%s: previouslyExported = %v, want %v", tc.name, got, tc.wantReused)
		}
	}
}
