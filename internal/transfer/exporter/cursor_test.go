package exporter

import (
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"go.uber.org/zap"

	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
)

// Regression for the keyset-pagination truncation bug: after column rename
// (export.columns.rename) the cursor continuation values were located by the
// renamed output name, so a renamed PK never matched, newLast stayed nil and
// the export silently stopped after the first page (WHERE pk > NULL matches
// nothing). The cursor must be resolved against sqlNames — the SELECT list
// order — and a missing PK column must fail loudly instead of truncating.
func TestFetchBatchCursorWithRenamedPK(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	e := New(db, Config{OutputDir: t.TempDir(), PageSize: 100, DBType: "postgres", Logger: zap.NewNop()})

	tbl := &md.TableDef{TableSchema: "SCOTT", TableName: "EMP"}
	// Renamed projection: source id → output EMP_ID; SELECT list order is
	// sqlNames (source names), result rows mirror that order.
	columns := []ColumnInfo{{Name: "EMP_ID"}, {Name: "NAME"}}
	sqlNames := []string{"id", "name"}

	mock.ExpectQuery(`SELECT .+ FROM .+"EMP"`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(int64(7), "KATE"))

	rows, last, err := e.fetchBatch(t.Context(), tbl, columns, sqlNames, []string{"id"}, nil, 0)
	if err != nil {
		t.Fatalf("fetchBatch: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if len(last) != 1 {
		t.Fatalf("cursor values = %v, want exactly one", last)
	}
	if v, ok := last[0].(int64); !ok || v != 7 {
		t.Errorf("cursor value = %v (%T), want 7 (int64) — renamed PK must still land in the cursor", last[0], last[0])
	}
}

// A PK column excluded from the projection makes keyset pagination impossible;
// that must surface as an error, not as a silent one-page export.
func TestFetchBatchCursorMissingPKFailsLoudly(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	e := New(db, Config{OutputDir: t.TempDir(), PageSize: 100, DBType: "postgres", Logger: zap.NewNop()})

	tbl := &md.TableDef{TableSchema: "SCOTT", TableName: "EMP"}
	columns := []ColumnInfo{{Name: "NAME"}}
	sqlNames := []string{"name"}

	mock.ExpectQuery(`SELECT .+ FROM .+"EMP"`).
		WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("KATE"))

	if _, _, err := e.fetchBatch(t.Context(), tbl, columns, sqlNames, []string{"id"}, nil, 0); err == nil {
		t.Fatal("missing PK column must fail loudly, got nil error")
	}
}
