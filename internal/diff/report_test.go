package diff

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xuri/excelize/v2"
)

func TestReport_Exports(t *testing.T) {
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"}, [2]string{"v", "TEXT"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	insertRows(t, leftDB, "t", []string{"id", "v"},
		[]any{1, "same"}, []any{2, "left-only"}, []any{3, "old"}, []any{4, "<script>alert(1)</script>"})
	insertRows(t, rightDB, "t", []string{"id", "v"},
		[]any{1, "same"}, []any{3, "new"}, []any{4, "<script>alert(2)</script>"}, []any{9, "right-only"})

	summaries, store := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, nil)
	assertTable(t, summaryOf(t, summaries, "main.t"), StatusDifferent, 4, 4, 1, 1, 1, 2)

	dir := t.TempDir()
	rep, err := FinalizeReport(context.Background(), store,
		EndpointInfo{Label: "left", Type: "sqlite3"}, EndpointInfo{Label: "right", Type: "sqlite3"}, nil,
		time.Now().Add(-1500*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != "DIFFERENT" || rep.Totals.Different != 1 || rep.Totals.ModifiedRows != 2 {
		t.Errorf("report status=%s totals=%+v", rep.Status, rep.Totals)
	}
	if rep.DurationMs < 1000 {
		t.Errorf("duration_ms = %d, want the measured run time", rep.DurationMs)
	}

	for _, format := range ReportFormats {
		paths, err := WriteReport(context.Background(), store, dir, format)
		if err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		for _, p := range paths {
			st, err := os.Stat(p)
			if err != nil || st.Size() == 0 {
				t.Errorf("%s: %s missing or empty (%v)", format, p, err)
			}
		}
	}
	if _, err := WriteReport(context.Background(), store, dir, "pdf"); err == nil {
		t.Error("unsupported format must be rejected")
	}

	// JSON round-trips into the public report type.
	raw, _ := os.ReadFile(filepath.Join(dir, reportJSON))
	var back Report
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Status != "DIFFERENT" || len(back.Tables) != 1 || back.Tables[0].Modified != 2 || back.Left.Label != "left" {
		t.Errorf("json report: %+v", back)
	}

	// CSV lists exactly the stored differences.
	f, err := os.Open(filepath.Join(dir, reportRows))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	records, err := csv.NewReader(f).ReadAll()
	f.Close()
	if err != nil || len(records) != 5 { // header + 2 modified + 1 left-only + 1 right-only
		t.Errorf("csv records = %d, %v; want 5", len(records), err)
	}

	// XLSX opens and carries the same rows.
	xf, err := excelize.OpenFile(filepath.Join(dir, reportXLSX))
	if err != nil {
		t.Fatal(err)
	}
	defer xf.Close()
	xrows, err := xf.GetRows("Row diffs")
	if err != nil || len(xrows) != 5 {
		t.Errorf("xlsx row diffs = %d, %v; want 5", len(xrows), err)
	}
	srows, err := xf.GetRows("Summary")
	if err != nil || len(srows) != 2 || srows[1][3] != "DIFFERENT" {
		t.Errorf("xlsx summary = %v, %v", srows, err)
	}

	// HTML embeds the data without letting a value break out of the element.
	html, _ := os.ReadFile(filepath.Join(dir, reportHTML))
	page := string(html)
	if !strings.Contains(page, `id="diff-data"`) || strings.Count(page, "</script>") != 2 {
		t.Errorf("html report must hold exactly one data element and one script block")
	}
	if strings.Contains(page, "<script>alert(1)</script>") || strings.Contains(page, `<script>alert(2)`) {
		t.Errorf("html report leaks a stored value as markup")
	}
	if !strings.Contains(page, `\u003cscript\u003ealert(1)`) { // encoding/json's HTML-safe escaping
		t.Errorf("html report must keep the (escaped) stored value for display")
	}
}

func TestReport_HTMLIsSelfContained(t *testing.T) {
	tbl := mkTable("main", "t", []string{"id"}, [2]string{"id", "INTEGER"})
	leftDB, rightDB := openSQLite(t, "left.db"), openSQLite(t, "right.db")
	createTable(t, leftDB, tbl)
	createTable(t, rightDB, tbl)
	_, store := runCompare(t, leftDB, rightDB, []pair{{tbl, tbl}}, nil)
	page, err := WriteReport(context.Background(), store, t.TempDir(), "html")
	if err != nil {
		t.Fatal(err)
	}
	html, _ := os.ReadFile(page[0])
	if strings.Contains(string(html), "src=\"http") || strings.Contains(string(html), "href=\"http") {
		t.Errorf("html report must not reference external resources")
	}
	// A later export sees the same outcome as the run that produced it.
	rep, err := LoadReport(context.Background(), store)
	if err != nil || rep.Status != "EQUAL" {
		t.Errorf("reloaded report = %+v, %v", rep, err)
	}
}
