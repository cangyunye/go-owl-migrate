//go:build e2e

// export data × Oracle 真库：以带时分的 DATE 为主键的表，键集分页不得丢行。
//
// go-ora 把类型无法从语句推导的时间参数（比较谓词里的游标）按 TIMESTAMP WITH TIME ZONE
// 发送，Oracle 再按会话时区（go-ora 设为客户端本地时区）读取；而 DATE/TIMESTAMP 列读回来
// 是 UTC 墙钟。客户端时区非 UTC 时，每页游标之后偏移量小时内的行会被下一页跳过。
// 2026-12-05 在 Oracle 23ai（客户端 UTC+8）复现：300 行、页大小 50，只导出 280 行。
// 测试机的时区决定这个用例的力度：UTC 下客户端上它无论如何都会通过。
package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
	"github.com/cangyunye/go-owl-migrate/internal/transfer/exporter"
)

func TestE2E_Export_OracleTemporalKeyset(t *testing.T) {
	d := &diffLiveDialects[2]
	if d.typ != "oracle" {
		t.Fatalf("fixture order changed: %s is not the Oracle dialect", d.typ)
	}
	adminDSN := diffLiveAdmin(t, d)
	admin, err := openDB(config.DBConfig{Type: d.typ, DSN: adminDSN})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	d.drop(t, admin) // a leftover of an aborted run
	ls, _ := d.reset(t, admin)
	t.Cleanup(func() { d.drop(t, admin) })
	ldsn, _ := d.schemaDSN(adminDSN, ls)
	side := d.openSide(t, ldsn, ls)

	const total = 300
	diffLiveExec(t, side.db, `CREATE TABLE owl_cursor (k DATE PRIMARY KEY, v VARCHAR2(20))`)
	tx, err := side.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < total; i++ {
		// one key every 97 minutes: keys at every hour of the day
		k := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * 97 * time.Minute)
		if _, err := tx.Exec(`INSERT INTO owl_cursor VALUES (TO_DATE(:1, 'YYYY-MM-DD HH24:MI:SS'), :2)`,
			k.Format("2006-01-02 15:04:05"), fmt.Sprintf("v%d", i)); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	schema, table := strings.ToUpper(ls), "OWL_CURSOR"
	tbl := &md.TableDef{TableSchema: schema, TableName: table, TableType: "TABLE",
		PrimaryKeys: []*md.PrimaryKeyDef{{TableSchema: schema, TableName: table, ColumnName: "K", OrdinalPosition: 1}},
		Columns: []*md.ColumnDef{
			{TableSchema: schema, TableName: table, ColumnName: "K", DataType: "DATE", Nullable: "NO"},
			{TableSchema: schema, TableName: table, ColumnName: "V", DataType: "VARCHAR2", DataLength: 20},
		}}

	// Several pages: every cursor bind after the first page is exercised.
	dir := t.TempDir()
	exp := exporter.New(side.db, exporter.Config{OutputDir: dir, PageSize: 50, MaxWorkers: 1, CSVDelimiter: ",", CSVHeader: true,
		CSVNullRep: "\\N", DBType: d.typ, Logger: zap.NewNop(), ProgressOut: os.Stderr})
	res, err := exp.ExportTables(context.Background(), []*md.TableDef{tbl}, map[string][]string{schema + "." + table: {"K"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Error != nil {
		t.Fatalf("export result: %+v", res)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.csv"))
	if len(files) != 1 {
		t.Fatalf("export wrote %d csv files (%v), want one", len(files), files)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if got := len(lines) - 1; got != total {
		t.Errorf("page size 50: the table holds %d rows, the export wrote %d", total, got)
	}
	keys := map[string]bool{}
	for _, l := range lines[1:] {
		keys[strings.SplitN(l, ",", 2)[0]] = true
	}
	if len(keys) != total {
		t.Errorf("the export holds %d distinct keys, want %d", len(keys), total)
	}
	if _, offset := time.Now().Zone(); offset == 0 {
		t.Log("this machine runs on UTC: the cursor trap this test guards against does not show here")
	}
}
