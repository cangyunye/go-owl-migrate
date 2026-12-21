package exporter

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Cut to seconds, a table keyed by a TIMESTAMP lost all but one key value
// (257 distinct keys became 20240615083000). Sub-second digits are kept;
// a zoned column keeps its offset, a zone-less one only its wall clock.
func TestFormatTimeValue(t *testing.T) {
	utc := time.FixedZone("UTC", 0)
	plus8 := time.FixedZone("plus8", 8*3600)
	whole := time.Date(2024, 6, 15, 8, 30, 0, 0, utc)
	micro := time.Date(2024, 6, 15, 8, 30, 0, 123456000, utc)
	half := time.Date(2024, 6, 15, 16, 30, 0, 500000000, plus8)

	for _, tc := range []struct {
		name    string
		t       time.Time
		colType string
		compact string
		sqlText string
	}{
		{"whole second is unchanged", whole, "TimeStampDTY", "20240615083000", "2024-06-15 08:30:00"},
		{"fraction is kept", micro, "TimeStampDTY", "20240615083000.123456", "2024-06-15 08:30:00.123456"},
		{"trailing zeros are trimmed", half, "", "20240615163000.5", "2024-06-15 16:30:00.5"},
		{"zoned column keeps its offset", micro, "TimeStampTZ_DTY", "20240615083000.123456+00:00", "2024-06-15 08:30:00.123456+00:00"},
		{"zoned column in another zone", half, "TIMESTAMP(6) WITH TIME ZONE", "20240615163000.5+08:00", "2024-06-15 16:30:00.5+08:00"},
		{"local time zone with a zone", half.In(time.Local), "timestamptz", half.In(time.Local).Format("20060102150405.999999999-07:00"), half.In(time.Local).Format("2006-01-02 15:04:05.999999999-07:00")},
		{"plain column drops the location", half, "", "20240615163000.5", "2024-06-15 16:30:00.5"},
		{"whole second with a zone", whole, "TimeStampLTZ_DTY", "20240615083000+00:00", "2024-06-15 08:30:00+00:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			col := ColumnInfo{Name: "T", TypeName: tc.colType}
			if got := formatTimeValue(tc.t, col, true); got != tc.compact {
				t.Errorf("compact = %q, want %q", got, tc.compact)
			}
			if got := formatTimeValue(tc.t, col, false); got != tc.sqlText {
				t.Errorf("sql text = %q, want %q", got, tc.sqlText)
			}
		})
	}
}

// isZonedTimestamp covers the catalog spellings, go-ora's runtime names and
// PostgreSQL's timestamptz, and nothing else.
func TestIsZonedTimestamp(t *testing.T) {
	zoned := []string{
		"TIMESTAMP WITH TIME ZONE", "TIMESTAMP(6) WITH LOCAL TIME ZONE", "DATETIME WITH TIME ZONE",
		"TimeStampTZ_DTY", "TimeStampLTZ_DTY", "timestamptz", "TIMESTAMP WITH TIME ZONE",
	}
	plain := []string{"", "TIMESTAMP", "TimeStampDTY", "TIMESTAMP(6)", "timestamp", "DATE", "DATETIME", "TIME", "NUMBER"}
	for _, ty := range zoned {
		if !isZonedTimestamp(ty) {
			t.Errorf("%q is a zoned type", ty)
		}
	}
	for _, ty := range plain {
		if isZonedTimestamp(ty) {
			t.Errorf("%q is not a zoned type", ty)
		}
	}
}

// The CSV and SQL writers render time.Time through formatTimeValue.
func TestWriters_KeepSubsecondAndZone(t *testing.T) {
	dir := t.TempDir()
	plus8 := time.FixedZone("plus8", 8*3600)
	value := time.Date(2024, 6, 15, 16, 30, 0, 123456000, plus8)
	cols := []ColumnInfo{{Name: "S", TypeName: "TimeStampDTY"}, {Name: "Z", TypeName: "TimeStampTZ_DTY"}}
	row := []any{value, value}

	csv := &csvWriter{path: filepath.Join(dir, "t.csv"), delim: ",", quote: `"`, nullRep: `\N`, term: "\n", header: true}
	if err := csv.WriteHeader(cols); err != nil {
		t.Fatal(err)
	}
	if err := csv.WriteRow(row, cols); err != nil {
		t.Fatal(err)
	}
	if err := csv.Close(); err != nil {
		t.Fatal(err)
	}
	csvData, _ := os.ReadFile(csv.path)
	if got, want := string(csvData), "S,Z\n20240615163000.123456,20240615163000.123456+08:00\n"; got != want {
		t.Errorf("csv = %q, want %q", got, want)
	}

	sql := newTestSQLWriter(filepath.Join(dir, "t.insert.sql"))
	if err := sql.WriteHeader(cols); err != nil {
		t.Fatal(err)
	}
	if err := sql.WriteRow(row, cols); err != nil {
		t.Fatal(err)
	}
	if err := sql.Close(); err != nil {
		t.Fatal(err)
	}
	sqlData, _ := os.ReadFile(sql.path)
	for _, want := range []string{"'2024-06-15 16:30:00.123456'", "'2024-06-15 16:30:00.123456+08:00'"} {
		if !strings.Contains(string(sqlData), want) {
			t.Errorf("sql output lacks %s:\n%s", want, sqlData)
		}
	}
}

func newTestSQLWriter(path string) *sqlWriter {
	return &sqlWriter{
		path:       path,
		schema:     "S",
		table:      "T",
		quoter:     func(s string) string { return `"` + s + `"` },
		dialect:    "oracle",
		nullMarker: `\N`,
		batchSize:  100,
	}
}
