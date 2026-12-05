package exporter

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsBinaryType_DriverTypeNames(t *testing.T) {
	for _, name := range []string{"BLOB", "OCIBlobLocator", "bytea", "RAW", "LongRaw", "LONG RAW", "VARBINARY", "LONGVARBINARY"} {
		if !isBinaryType(name) {
			t.Errorf("isBinaryType(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"VARCHAR", "CLOB", "LongVarChar", "NUMBER", ""} {
		if isBinaryType(name) {
			t.Errorf("isBinaryType(%q) = true, want false", name)
		}
	}
}

// go-ora reports Oracle BLOB columns as LongRaw; they must still be
// hex-encoded instead of writing raw bytes into the export file.
func TestCSVWriter_HexEncodesLongRaw(t *testing.T) {
	dir := t.TempDir()
	w := &csvWriter{
		path:    filepath.Join(dir, "t.csv"),
		delim:   ",",
		quote:   "\"",
		nullRep: "\\N",
		term:    "\n",
		header:  true,
	}
	cols := []ColumnInfo{{Name: "ID"}, {Name: "AVATAR", TypeName: "LongRaw"}}
	if err := w.WriteHeader(cols); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteRow([]any{1, []byte{0xDE, 0xAD, 0xBE, 0xEF}}, cols); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(w.path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, "deadbeef") {
		t.Fatalf("LongRaw should be hex-encoded, got %q", got)
	}
	if strings.ContainsRune(got, 0xDE) {
		t.Fatalf("raw binary leaked into CSV: %q", got)
	}
}
