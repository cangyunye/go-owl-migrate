package exporter

import (
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"go.uber.org/zap"

	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
)

// From the second page on, a composite key on Oracle takes the expanded
// cursor predicate and is bound once per occurrence, in SQL order: a key
// compared behind a conversion is bound behind that conversion every time.
func TestFetchBatch_CompositeCursorBindOrder(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	e := New(db, Config{OutputDir: t.TempDir(), PageSize: 100, DBType: "oracle", Logger: zap.NewNop()})

	tbl := &md.TableDef{TableSchema: "SCOTT", TableName: "LOG", Columns: []*md.ColumnDef{
		{ColumnName: "T", DataType: "DATE"},
		{ColumnName: "N", DataType: "NUMBER"},
	}}
	columns := []ColumnInfo{{Name: "T"}, {Name: "N"}}
	names := []string{"T", "N"}
	keys := []string{"T", "N"}
	day := time.Date(2026, 1, 4, 5, 6, 7, 0, time.UTC)
	// The temporal key travels as text behind TO_TIMESTAMP (see cursorBind).
	text := "2026-01-04 05:06:07.000000"
	conv := `TO_TIMESTAMP\(:1, 'YYYY-MM-DD HH24:MI:SS\.FF6'\)`

	mock.ExpectQuery(`SELECT "T", "N" FROM "SCOTT"\."LOG" WHERE \("T" >= `+conv+
		` AND \(\("T" > TO_TIMESTAMP\(:2, 'YYYY-MM-DD HH24:MI:SS\.FF6'\)\) OR \("T" = TO_TIMESTAMP\(:3, 'YYYY-MM-DD HH24:MI:SS\.FF6'\) AND "N" > :4\)\)\) ORDER BY "T", "N" FETCH NEXT 100 ROWS ONLY`).
		WithArgs(text, text, text, int64(7)).
		WillReturnRows(sqlmock.NewRows(names).AddRow(day.Add(time.Hour), int64(8)))

	rows, last, err := e.fetchBatch(t.Context(), tbl, columns, names, keys, []any{day, int64(7)}, 0)
	if err != nil {
		t.Fatalf("fetchBatch: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if len(last) != 2 || !last[0].(time.Time).Equal(day.Add(time.Hour)) || last[1] != int64(8) {
		t.Errorf("cursor continuation = %#v", last)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("the cursor must be bound in SQL order: %v", err)
	}
}
