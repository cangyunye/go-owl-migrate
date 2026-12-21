package exporter

import (
	"strings"
	"testing"

	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
)

// The agent driver (owljdbc) names no column types: without the catalog type
// as the fallback, every agent-channel export saw "" and wrote BLOB/RAW
// values as raw bytes instead of hex, and could not tell a zoned timestamp
// from a plain one. A type the driver does report still wins.
func TestAlignColumnsToDef_TypeNameFallback(t *testing.T) {
	e := New(nil, Config{DBType: "oracle"})
	tbl := &md.TableDef{TableSchema: "OWLE2E", TableName: "T", Columns: []*md.ColumnDef{
		{ColumnName: "ID", DataType: "NUMBER(10)"},
		{ColumnName: "B", DataType: "BLOB"},
		{ColumnName: "R", DataType: "RAW(16)"},
		{ColumnName: "Z", DataType: "TIMESTAMP(6) WITH TIME ZONE"},
		{ColumnName: "S", DataType: "TIMESTAMP(6)"},
	}}
	names := []string{"ID", "B", "R", "Z", "S"}

	reported := []ColumnInfo{
		{Name: "ID", TypeName: "NUMBER"},
		{Name: "B", TypeName: "OCIBlobLocator"},
		{Name: "R", TypeName: "RAW"},
		{Name: "Z", TypeName: "TimeStampTZ_DTY"},
		{Name: "S", TypeName: "TimeStampDTY"},
	}
	unnamed := make([]ColumnInfo, len(reported))
	for i, c := range reported {
		unnamed[i] = ColumnInfo{Name: c.Name}
	}

	for name, dbCols := range map[string][]ColumnInfo{"go-ora": reported, "owljdbc agent": unnamed} {
		cols, sqlNames, err := e.alignColumnsToDef(tbl, dbCols)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Join(sqlNames, ",") != strings.Join(names, ",") {
			t.Errorf("%s: SQL names = %v", name, sqlNames)
		}
		if got := cols[1].TypeName; !isBinaryType(got) {
			t.Errorf("%s: BLOB column type = %q, not seen as binary", name, got)
		}
		if got := cols[2].TypeName; !isBinaryType(got) {
			t.Errorf("%s: RAW column type = %q, not seen as binary", name, got)
		}
		if got := cols[3].TypeName; !isZonedTimestamp(got) {
			t.Errorf("%s: zoned column type = %q, not seen as zoned", name, got)
		}
		if got := cols[4].TypeName; isZonedTimestamp(got) {
			t.Errorf("%s: plain timestamp type = %q, seen as zoned", name, got)
		}
	}

	cols, _, _ := e.alignColumnsToDef(tbl, reported)
	if cols[1].TypeName != "OCIBlobLocator" || cols[3].TypeName != "TimeStampTZ_DTY" {
		t.Errorf("a reported type must not be replaced by the catalog one: %q %q", cols[1].TypeName, cols[3].TypeName)
	}
}
