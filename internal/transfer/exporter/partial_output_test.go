package exporter

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"go.uber.org/zap"

	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
)

// A table whose export fails after its first page leaves no output behind:
// a file cut short looks complete to whatever consumes the directory next
// (the import step, the artifact archive, a downstream job).
func TestExportOneTable_FailedTableLeavesNoFile(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	dir := t.TempDir()
	e := New(db, Config{OutputDir: dir, PageSize: 2, CSVHeader: true, DBType: "postgres", Logger: zap.NewNop()})
	tbl := &md.TableDef{TableSchema: "SCOTT", TableName: "EMP",
		Columns: []*md.ColumnDef{{ColumnName: "id"}, {ColumnName: "name"}}}
	keys := map[string][]string{"SCOTT.EMP": {"id"}}
	file := filepath.Join(dir, "scott.emp.csv")

	mock.ExpectQuery(`SELECT \* FROM "SCOTT"\."EMP" WHERE 1=0`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name"}))
	// First page: two rows, a full page, so the loop asks for the next one.
	mock.ExpectQuery(`SELECT "id", "name" FROM "SCOTT"\."EMP" ORDER BY "id" LIMIT 2`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(int64(1), "a").AddRow(int64(2), "b"))
	// Second page fails.
	mock.ExpectQuery(`SELECT "id", "name" FROM "SCOTT"\."EMP" WHERE "id" > \$1 ORDER BY "id" LIMIT 2`).
		WithArgs(int64(2)).
		WillReturnError(errors.New("ORA-01796: this operator cannot be used with lists"))

	res := e.exportOneTable(context.Background(), tbl, keys)
	if res.Error == nil {
		t.Fatal("the failed batch must fail the table")
	}
	if _, serr := os.Stat(file); !os.IsNotExist(serr) {
		t.Errorf("a failed table left its partial file behind (stat err = %v)", serr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// The control: a table exported to the end keeps its file.
func TestExportOneTable_CompletedTableKeepsFile(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	dir := t.TempDir()
	e := New(db, Config{OutputDir: dir, PageSize: 2, CSVHeader: true, DBType: "postgres", Logger: zap.NewNop()})
	tbl := &md.TableDef{TableSchema: "SCOTT", TableName: "EMP",
		Columns: []*md.ColumnDef{{ColumnName: "id"}, {ColumnName: "name"}}}
	keys := map[string][]string{"SCOTT.EMP": {"id"}}

	mock.ExpectQuery(`SELECT \* FROM "SCOTT"\."EMP" WHERE 1=0`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name"}))
	// One row on the first page: short of the page size, the export ends.
	mock.ExpectQuery(`SELECT "id", "name" FROM "SCOTT"\."EMP" ORDER BY "id" LIMIT 2`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(int64(1), "a"))

	res := e.exportOneTable(context.Background(), tbl, keys)
	if res.Error != nil || res.Rows != 1 {
		t.Fatalf("export result: %+v", res)
	}
	if data, rerr := os.ReadFile(filepath.Join(dir, "scott.emp.csv")); rerr != nil || string(data) != "id,name\n1,a\n" {
		t.Errorf("output file = %q, err = %v", data, rerr)
	}
}
