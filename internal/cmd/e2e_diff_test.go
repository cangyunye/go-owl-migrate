//go:build e2e

// diff / diff sync × 真库闭环：同一方言的左右两库（两个 schema），以真实命令行跑
//
//	比对 → dry-run → 同步到右库 → 复检 → 执行回滚脚本（右库恢复原样）
//	     → SQL 脚本模式手工执行 → 反向同步到左库 → 回滚
//
// 夹具覆盖只有真库才能验证的部分：各方言的元数据抽取与主键识别、复合主键 (id, seq)
// 的 keyset 分批、外键父子表的删除/插入顺序、高精度 DECIMAL 主键的精确定位、含引号/
// 换行/中文/反斜杠的字符串主键、二进制与日期主键，以及各方言的类型矩阵（BLOB/CLOB、
// 时区时间戳、BIT、JSON、无符号大整数……）经驱动读出再回绑写入、再以字面量回滚的保真度。
//
// DSN 走环境变量（OWL_E2E_MYSQL_DSN / OWL_E2E_PG_DSN / OWL_E2E_ORACLE_ADMIN_DSN，需建
// schema 的权限），未设置时回退到 testdata/db/docker-compose.yaml 的开发库；不可达即
// skip。测试只在自己的 owl_diff_e2e_l / owl_diff_e2e_r 两个 schema 里读写。
package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/diff"
)

const (
	diffLiveL = "owl_diff_e2e_l"
	diffLiveR = "owl_diff_e2e_r"
	// diffLivePW is the password of the two throwaway Oracle users.
	diffLivePW = "DiffE2e123"
	// diffLiveBatch is deliberately odd and small: the events table spans
	// many keyset batches, and a batch boundary rarely lines up with a key.
	diffLiveBatch = "97"
)

type row map[string]any

// diffLive describes one database family for the closed loop.
type diffLive struct {
	name   string
	typ    string
	envKey string
	defDSN string
	upper  bool // unquoted identifiers are stored upper case (Oracle)
	// schemaDSN returns the DSN of a connection whose own schema is the given one.
	schemaDSN func(admin string, schema string) (string, error)
	// drop removes both schemas and whatever they hold.
	drop func(t *testing.T, admin *sql.DB)
	// reset drops and recreates both schemas; it returns their names.
	reset func(t *testing.T, admin *sql.DB) (l, r string)
	// ddl creates one table in the connection's own schema.
	ddl func(table string) string
	// cols lists the columns of a table in INSERT order.
	cols func(table string) []string
	// adjust adapts one seed value to the dialect.
	adjust func(table, col string, v any) any
}

var diffLiveDialects = []diffLive{
	{
		name: "mysql", typ: "mysql", envKey: "OWL_E2E_MYSQL_DSN",
		defDSN: "root:root123456@tcp(127.0.0.1:3306)/",
		schemaDSN: func(admin, schema string) (string, error) {
			cfg, err := mysql.ParseDSN(admin)
			if err != nil {
				return "", err
			}
			cfg.DBName = schema
			return cfg.FormatDSN(), nil
		},
		drop: func(t *testing.T, admin *sql.DB) {
			t.Helper()
			for _, s := range []string{diffLiveL, diffLiveR} {
				diffLiveExec(t, admin, "DROP DATABASE IF EXISTS `"+s+"`")
			}
		},
		reset: func(t *testing.T, admin *sql.DB) (string, string) {
			t.Helper()
			for _, s := range []string{diffLiveL, diffLiveR} {
				diffLiveExec(t, admin, "CREATE DATABASE `"+s+"` CHARACTER SET utf8mb4")
			}
			return diffLiveL, diffLiveR
		},
		ddl: func(table string) string {
			switch table {
			case "emp":
				return "CREATE TABLE emp (id INT PRIMARY KEY, name VARCHAR(50) NOT NULL, amount DECIMAL(14,2), status CHAR(1), created_at DATETIME(3), updated_at VARCHAR(30), note TEXT)"
			case "events":
				return "CREATE TABLE events (id INT, seq INT, payload VARCHAR(100), amount DECIMAL(14,2), ts DATETIME(3), PRIMARY KEY (id, seq))"
			case "parent":
				return "CREATE TABLE parent (id INT PRIMARY KEY, name VARCHAR(50))"
			case "child":
				return "CREATE TABLE child (id INT PRIMARY KEY, pid INT NOT NULL, name VARCHAR(50), CONSTRAINT fk_child_parent FOREIGN KEY (pid) REFERENCES parent (id))"
			case "kinds":
				return "CREATE TABLE kinds (id INT PRIMARY KEY, big_int BIGINT, huge DECIMAL(30,2), dbl DOUBLE, flt FLOAT, flag TINYINT(1), d DATE, ts DATETIME(6), tstz TIMESTAMP(6), tm TIME(3), bin VARBINARY(16), blobs BLOB, textc TEXT, ch CHAR(5), vc VARCHAR(20), js JSON, bits BIT(8), u BIGINT UNSIGNED)"
			case "kstr":
				return "CREATE TABLE kstr (k VARCHAR(200) PRIMARY KEY, v VARCHAR(50))"
			case "kdec":
				return "CREATE TABLE kdec (k DECIMAL(30,2) PRIMARY KEY, v VARCHAR(50))"
			case "kdate":
				return "CREATE TABLE kdate (k DATE PRIMARY KEY, v VARCHAR(50))"
			case "kts":
				return "CREATE TABLE kts (k DATETIME(3) PRIMARY KEY, v VARCHAR(50))"
			case "kbin":
				return "CREATE TABLE kbin (k VARBINARY(16) PRIMARY KEY, v VARCHAR(50))"
			case "same":
				return "CREATE TABLE same (id INT PRIMARY KEY, v VARCHAR(50))"
			case "lonly":
				return "CREATE TABLE lonly (id INT PRIMARY KEY, v VARCHAR(50))"
			}
			return ""
		},
		cols:   func(table string) []string { return diffLiveCols[table]["mysql"] },
		adjust: func(_, _ string, v any) any { return v },
	},
	{
		name: "postgres", typ: "postgres", envKey: "OWL_E2E_PG_DSN",
		defDSN:    "host=127.0.0.1 port=5432 user=postgres password=postgres123 dbname=postgres_db sslmode=disable",
		schemaDSN: func(admin, _ string) (string, error) { return admin, nil },
		drop: func(t *testing.T, admin *sql.DB) {
			t.Helper()
			for _, s := range []string{diffLiveL, diffLiveR} {
				diffLiveExec(t, admin, "DROP SCHEMA IF EXISTS "+s+" CASCADE")
			}
		},
		reset: func(t *testing.T, admin *sql.DB) (string, string) {
			t.Helper()
			for _, s := range []string{diffLiveL, diffLiveR} {
				diffLiveExec(t, admin, "CREATE SCHEMA "+s)
			}
			return diffLiveL, diffLiveR
		},
		ddl: func(table string) string {
			switch table {
			case "emp":
				return "CREATE TABLE emp (id INTEGER PRIMARY KEY, name VARCHAR(50) NOT NULL, amount NUMERIC(14,2), status CHAR(1), created_at TIMESTAMP(3), updated_at VARCHAR(30), note TEXT)"
			case "events":
				return "CREATE TABLE events (id INTEGER, seq INTEGER, payload VARCHAR(100), amount NUMERIC(14,2), ts TIMESTAMP(3), PRIMARY KEY (id, seq))"
			case "parent":
				return "CREATE TABLE parent (id INTEGER PRIMARY KEY, name VARCHAR(50))"
			case "child":
				return "CREATE TABLE child (id INTEGER PRIMARY KEY, pid INTEGER NOT NULL REFERENCES parent (id), name VARCHAR(50))"
			case "kinds":
				return "CREATE TABLE kinds (id INTEGER PRIMARY KEY, big_int BIGINT, huge NUMERIC(30,2), dbl DOUBLE PRECISION, flt REAL, flag BOOLEAN, d DATE, ts TIMESTAMP(6), tstz TIMESTAMPTZ(6), tm TIME(3), bin BYTEA, blobs BYTEA, textc TEXT, ch CHAR(5), vc VARCHAR(20), js JSONB)"
			case "kstr":
				return "CREATE TABLE kstr (k VARCHAR(200) PRIMARY KEY, v VARCHAR(50))"
			case "kdec":
				return "CREATE TABLE kdec (k NUMERIC(30,2) PRIMARY KEY, v VARCHAR(50))"
			case "kdate":
				return "CREATE TABLE kdate (k DATE PRIMARY KEY, v VARCHAR(50))"
			case "kts":
				return "CREATE TABLE kts (k TIMESTAMP(3) PRIMARY KEY, v VARCHAR(50))"
			case "kbin":
				return "CREATE TABLE kbin (k BYTEA PRIMARY KEY, v VARCHAR(50))"
			case "same":
				return "CREATE TABLE same (id INTEGER PRIMARY KEY, v VARCHAR(50))"
			case "lonly":
				return "CREATE TABLE lonly (id INTEGER PRIMARY KEY, v VARCHAR(50))"
			}
			return ""
		},
		cols:   func(table string) []string { return diffLiveCols[table]["postgres"] },
		adjust: func(_, _ string, v any) any { return v },
	},
	{
		name: "oracle", typ: "oracle", envKey: "OWL_E2E_ORACLE_ADMIN_DSN", upper: true,
		defDSN: "oracle://system:Oracle123!@127.0.0.1:1521/XEPDB1",
		schemaDSN: func(admin, schema string) (string, error) {
			u, err := url.Parse(admin)
			if err != nil {
				return "", err
			}
			u.User = url.UserPassword(strings.ToLower(schema), diffLivePW)
			return u.String(), nil
		},
		drop: func(t *testing.T, admin *sql.DB) {
			t.Helper()
			for _, s := range []string{strings.ToUpper(diffLiveL), strings.ToUpper(diffLiveR)} {
				diffLiveExec(t, admin,
					"BEGIN EXECUTE IMMEDIATE 'DROP USER "+s+" CASCADE'; EXCEPTION WHEN OTHERS THEN IF SQLCODE != -1918 THEN RAISE; END IF; END;")
			}
		},
		reset: func(t *testing.T, admin *sql.DB) (string, string) {
			t.Helper()
			for _, s := range []string{strings.ToUpper(diffLiveL), strings.ToUpper(diffLiveR)} {
				diffLiveExec(t, admin,
					`CREATE USER `+s+` IDENTIFIED BY "`+diffLivePW+`" QUOTA UNLIMITED ON USERS`,
					"GRANT CREATE SESSION, CREATE TABLE TO "+s)
			}
			return strings.ToUpper(diffLiveL), strings.ToUpper(diffLiveR)
		},
		ddl: func(table string) string {
			switch table {
			case "emp":
				return "CREATE TABLE emp (id NUMBER(10) PRIMARY KEY, name VARCHAR2(50) NOT NULL, amount NUMBER(14,2), status CHAR(1), created_at TIMESTAMP(3), updated_at VARCHAR2(30), note CLOB)"
			case "events":
				return "CREATE TABLE events (id NUMBER(10), seq NUMBER(10), payload VARCHAR2(100), amount NUMBER(14,2), ts TIMESTAMP(3), PRIMARY KEY (id, seq))"
			case "parent":
				return "CREATE TABLE parent (id NUMBER(10) PRIMARY KEY, name VARCHAR2(50))"
			case "child":
				return "CREATE TABLE child (id NUMBER(10) PRIMARY KEY, pid NUMBER(10) NOT NULL, name VARCHAR2(50), CONSTRAINT fk_child_parent FOREIGN KEY (pid) REFERENCES parent (id))"
			case "kinds":
				return "CREATE TABLE kinds (id NUMBER(10) PRIMARY KEY, big_int NUMBER(19), huge NUMBER(30,2), dbl BINARY_DOUBLE, flt BINARY_FLOAT, flag NUMBER(1), d DATE, ts TIMESTAMP(6), tstz TIMESTAMP(6) WITH TIME ZONE, bin RAW(16), blobs BLOB, textc CLOB, ch CHAR(5), vc VARCHAR2(20), u NUMBER(20))"
			case "kstr":
				return "CREATE TABLE kstr (k VARCHAR2(200) PRIMARY KEY, v VARCHAR2(50))"
			case "kdec":
				return "CREATE TABLE kdec (k NUMBER(30,2) PRIMARY KEY, v VARCHAR2(50))"
			case "kdate":
				return "CREATE TABLE kdate (k DATE PRIMARY KEY, v VARCHAR2(50))"
			case "kts":
				return "CREATE TABLE kts (k TIMESTAMP(3) PRIMARY KEY, v VARCHAR2(50))"
			case "kbin":
				return "CREATE TABLE kbin (k RAW(16) PRIMARY KEY, v VARCHAR2(50))"
			case "same":
				return "CREATE TABLE same (id NUMBER(10) PRIMARY KEY, v VARCHAR2(50))"
			case "lonly":
				return "CREATE TABLE lonly (id NUMBER(10) PRIMARY KEY, v VARCHAR2(50))"
			}
			return ""
		},
		cols: func(table string) []string { return diffLiveCols[table]["oracle"] },
		adjust: func(_, col string, v any) any {
			switch {
			case col == "vc" && v == "": // Oracle keeps no empty string
				return nil
			case col == "flag": // BOOLEAN is NUMBER(1) here
				if v.(bool) {
					return int64(1)
				}
				return int64(0)
			case col == "u": // go-ora takes NUMBER as decimal text
				return strconv.FormatUint(v.(uint64), 10)
			}
			return v
		},
	},
}

// diffLiveCols lists each table's columns per dialect in INSERT order. The
// Oracle kinds table has no TIME (an interval there) and no JSON column.
var diffLiveCols = func() map[string]map[string][]string {
	common := map[string][]string{
		"emp":    {"id", "name", "amount", "status", "created_at", "updated_at", "note"},
		"events": {"id", "seq", "payload", "amount", "ts"},
		"parent": {"id", "name"},
		"child":  {"id", "pid", "name"},
		"kinds":  {"id", "big_int", "huge", "dbl", "flt", "flag", "d", "ts", "tstz", "tm", "bin", "blobs", "textc", "ch", "vc", "js", "bits", "u"},
		"kstr":   {"k", "v"},
		"kdec":   {"k", "v"},
		"kdate":  {"k", "v"},
		"kts":    {"k", "v"},
		"kbin":   {"k", "v"},
		"same":   {"id", "v"},
		"lonly":  {"id", "v"},
	}
	out := map[string]map[string][]string{}
	for tbl, cols := range common {
		out[tbl] = map[string][]string{"mysql": cols, "postgres": cols, "oracle": cols}
	}
	out["kinds"]["oracle"] = []string{"id", "big_int", "huge", "dbl", "flt", "flag", "d", "ts", "tstz", "bin", "blobs", "textc", "ch", "vc", "u"}
	out["kinds"]["postgres"] = []string{"id", "big_int", "huge", "dbl", "flt", "flag", "d", "ts", "tstz", "tm", "bin", "blobs", "textc", "ch", "vc", "js"}
	return out
}()

// diffLiveTables is every table of the loop in a stable order.
var diffLiveTables = []string{"child", "emp", "events", "kbin", "kdate", "kdec", "kinds", "kstr", "kts", "lonly", "parent", "same"}

// diffLiveSeedOrder loads a parent before its children.
var diffLiveSeedOrder = []string{"parent", "child", "emp", "events", "kinds", "kstr", "kdec", "kdate", "kts", "kbin", "same", "lonly"}

// ── fixtures ──

// fixtures returns the left and right rows of every table. The expected
// counters are derived from these very maps.
func (d *diffLive) fixtures() (left, right map[string][]row) {
	left, right = map[string][]row{}, map[string][]row{}
	clone := func(r row) row {
		out := row{}
		for k, v := range r {
			out[k] = v
		}
		return out
	}
	put := func(table string, l, r []row) {
		for _, x := range l {
			lr := clone(x)
			for k, v := range lr {
				lr[k] = d.adjust(table, k, v)
			}
			left[table] = append(left[table], lr)
		}
		for _, x := range r {
			rr := clone(x)
			for k, v := range rr {
				rr[k] = d.adjust(table, k, v)
			}
			right[table] = append(right[table], rr)
		}
	}
	tricky := "line1\nline2; it's 中文 😀 \\ done"

	// emp: head/middle/tail missing, extra and modified rows; row 14 differs
	// only in the ignored column.
	var el, er []row
	for id := 1; id <= 40; id++ {
		r := row{"id": int64(id), "name": fmt.Sprintf("emp-%02d", id), "amount": fmt.Sprintf("%d.50", id),
			"status": "A", "created_at": time.Date(2026, 1, 2, 3, 4, 5, 123000000, time.UTC).Add(time.Duration(id) * time.Hour),
			"updated_at": fmt.Sprintf("L-%02d", id), "note": nil}
		if id%2 == 0 {
			r["status"] = "B"
		}
		switch id {
		case 5:
			r["note"] = tricky
		case 7:
			r["note"] = strings.Repeat("long note ", 500) // 5000 bytes: a LOB on every dialect
		case 14:
			r["updated_at"] = "L-14 own"
		}
		el = append(el, r)
		rr := clone(r)
		rr["updated_at"] = fmt.Sprintf("R-%02d", id)
		switch id {
		case 10:
			rr["name"] = "emp-10 changed"
		case 11:
			rr["amount"] = "11.51"
		case 13: // one millisecond apart
			rr["created_at"] = r["created_at"].(time.Time).Add(time.Millisecond)
		}
		if id != 3 && id != 17 && id != 40 {
			er = append(er, rr)
		}
	}
	for _, id := range []int{0, 41, 42} {
		er = append(er, row{"id": int64(id), "name": fmt.Sprintf("extra-%02d", id), "amount": "0.01", "status": "X",
			"created_at": time.Date(2025, 12, 31, 23, 59, 59, 999000000, time.UTC), "updated_at": "R-extra", "note": "only on the right"})
	}
	put("emp", el, er)

	// events: the composite key (id, seq) across many keyset batches.
	var vl, vr []row
	for id := 1; id <= 200; id++ {
		for seq := 1; seq <= 6; seq++ {
			vl = append(vl, row{"id": int64(id), "seq": int64(seq), "payload": fmt.Sprintf("p-%03d-%d", id, seq),
				"amount": fmt.Sprintf("%d.%02d", id*seq, seq), "ts": time.Date(2026, 2, 3, 4, 5, 6, 789000000, time.UTC).Add(time.Duration(id*10+seq) * time.Minute)})
		}
	}
	for _, r := range vl {
		id, seq := r["id"].(int64), r["seq"].(int64)
		if (id*7+seq)%23 == 0 {
			continue // missing on the right
		}
		rr := clone(r)
		if (id*31+seq)%13 == 0 {
			rr["payload"] = "changed " + r["payload"].(string)
			rr["amount"] = "-1.00"
		}
		vr = append(vr, rr)
	}
	for i := 1; i <= 25; i++ { // keys beyond the left range: the tail sweep finds them
		vr = append(vr, row{"id": int64(1000 + i), "seq": int64(i % 7), "payload": "right only", "amount": "9.99", "ts": nil})
	}
	put("events", vl, vr)

	// parent/child: on the right, child 40 and parent 4 go (child first),
	// parents 2 and 3 and their children arrive (parents first).
	put("parent",
		[]row{{"id": int64(1), "name": "p1"}, {"id": int64(2), "name": "p2"}, {"id": int64(3), "name": "p3"}},
		[]row{{"id": int64(1), "name": "p1 changed"}, {"id": int64(4), "name": "p4"}})
	put("child",
		[]row{{"id": int64(10), "pid": int64(1), "name": "c10"}, {"id": int64(20), "pid": int64(2), "name": "c20"},
			{"id": int64(30), "pid": int64(3), "name": "c30"}, {"id": int64(35), "pid": int64(3), "name": nil}},
		[]row{{"id": int64(10), "pid": int64(1), "name": "c10 right"}, {"id": int64(11), "pid": int64(1), "name": "c11"},
			{"id": int64(40), "pid": int64(4), "name": "c40"}})

	// kinds: the type matrix. 2 is left-only, 7 right-only, 3 and 5 modified.
	kindsRow := func(id int) row {
		return row{"id": int64(id), "big_int": int64(9223372036854775807), "huge": "12345678901234567890.05",
			"dbl": 2.5e-10, "flt": float32(1024.25), "flag": id%2 == 0,
			"d": time.Date(2024, 2, 29, 0, 0, 0, 0, time.UTC), "ts": time.Date(2026, 5, 6, 7, 8, 9, 123456000, time.UTC),
			"tstz": time.Date(2026, 5, 6, 7, 8, 9, 654321000, time.FixedZone("+05:45", 5*3600+45*60)), "tm": "13:14:15.123",
			"bin":   []byte{0x00, 0xff, 0x10, 0x01, 0x80, 0x7f, 0x00, 0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08},
			"blobs": []byte{0x00, 0x01, 0xff, 0xfe, 'b', 'y', 't', 'e', 's'}, "textc": tricky, "ch": "ab", "vc": "",
			"js": `{"b": 2, "a": [1, 2, {"c": null}], "s": "é it's"}`, "bits": []byte{5}, "u": uint64(18446744073709551615)}
	}
	var kl, kr []row
	for id := 1; id <= 6; id++ {
		r := kindsRow(id)
		if id == 2 {
			r["dbl"], r["vc"], r["tm"] = -1.75, "two", "00:00:00.001"
		}
		kl = append(kl, r)
		if id == 2 {
			continue
		}
		rr := clone(r)
		switch id {
		case 3:
			rr["dbl"], rr["huge"] = 0.5, "-0.50"
			rr["textc"] = "changed"
			rr["bin"] = []byte{0xff}
			rr["tstz"] = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
			rr["flag"] = false
			rr["ts"] = time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
			rr["flt"] = float32(-0.5)
			rr["big_int"] = int64(-9223372036854775808)
			rr["blobs"] = []byte("other blob")
			rr["vc"] = "three"
		case 5:
			rr["d"] = time.Date(1999, 12, 31, 0, 0, 0, 0, time.UTC)
			rr["ch"] = "zz"
			rr["js"] = `[1]`
			rr["bits"] = []byte{255}
			rr["u"] = uint64(1)
			rr["tm"] = "23:59:59.999"
		}
		kr = append(kr, rr)
	}
	kr = append(kr, kindsRow(7))
	put("kinds", kl, kr)

	keys := []string{"O'Brien", "a\nb", "中文😀", " lead", "trail ", "x;y", "100%", `back\slash`, "tab\there", `quote"double`, "mixed ' and \\ and \n", "NULL", "0x1F", "são"}
	var sl, sr []row
	for i, k := range keys {
		r := row{"k": k, "v": fmt.Sprintf("v%d", i)}
		sl = append(sl, r)
		switch i {
		case 1, 4: // missing on the right
		case 3, 9:
			sr = append(sr, row{"k": k, "v": "changed"})
		default:
			sr = append(sr, r)
		}
	}
	sr = append(sr, row{"k": "Ø-extra", "v": "right only"}, row{"k": "z", "v": "right only"})
	put("kstr", sl, sr)

	put("kdec",
		[]row{{"k": "12345678901234567890.01", "v": "a"}, {"k": "12345678901234567890.02", "v": "b"}, {"k": "-0.50", "v": "c"},
			{"k": "0.00", "v": "d"}, {"k": "99999999999999999999.99", "v": "e"}},
		[]row{{"k": "12345678901234567890.02", "v": "b changed"}, {"k": "-0.50", "v": "c"}, {"k": "0.05", "v": "right only"}})
	// kdate: 300 keys over several keyset batches. Oracle's DATE carries a
	// time of day, so there the keys have hours and minutes; the others
	// have one key per day. kts is a TIMESTAMP key with hours, minutes,
	// seconds and milliseconds on every dialect. A keyset bound shifted by
	// a time zone (a driver trap on Oracle, see the engine's keyBind) skips
	// or repeats rows here.
	timeKeys := func(step time.Duration) (l, r []row) {
		for i := 0; i < 300; i++ {
			k := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * step)
			rec := row{"k": k, "v": fmt.Sprintf("t%03d", i)}
			l = append(l, rec)
			switch {
			case i%19 == 0: // missing on the right
			case i%23 == 0:
				r = append(r, row{"k": k, "v": "changed " + rec["v"].(string)})
			default:
				r = append(r, rec)
			}
		}
		r = append(r, row{"k": time.Date(2020, 6, 30, 12, 34, 56, 0, time.UTC), "v": "right only"},
			row{"k": time.Date(2030, 12, 31, 23, 59, 59, 0, time.UTC), "v": "right only tail"})
		return l, r
	}
	dayStep, timeStep := 24*time.Hour, 97*time.Minute
	if d.typ == "oracle" {
		dayStep = 97 * time.Minute // Oracle DATE keys: hours and minutes
	}
	dl, dr := timeKeys(dayStep)
	put("kdate", dl, dr)
	tl, tr := timeKeys(timeStep)
	for _, rs := range [][]row{tl, tr} {
		for _, r := range rs {
			r["k"] = r["k"].(time.Time).Add(123 * time.Millisecond)
		}
	}
	put("kts", tl, tr)
	bkey := func(b ...byte) []byte { return append([]byte{0x00, 0x01}, b...) }
	put("kbin",
		[]row{{"k": bkey(0x00, 0xff), "v": "k1"}, {"k": bkey(0x80, 0x7f), "v": "k2"}, {"k": bkey(0x10, 0x01), "v": "k3"}},
		[]row{{"k": bkey(0x80, 0x7f), "v": "k2 changed"}, {"k": bkey(0x10, 0x01), "v": "k3"}, {"k": bkey(0xff, 0xff), "v": "right only"}})
	put("same",
		[]row{{"id": int64(1), "v": "same"}, {"id": int64(2), "v": "rows"}, {"id": int64(3), "v": "on"}, {"id": int64(4), "v": "both"}, {"id": int64(5), "v": "sides"}},
		[]row{{"id": int64(1), "v": "same"}, {"id": int64(2), "v": "rows"}, {"id": int64(3), "v": "on"}, {"id": int64(4), "v": "both"}, {"id": int64(5), "v": "sides"}})
	put("lonly", []row{{"id": int64(1), "v": "left"}, {"id": int64(2), "v": "only"}}, nil)
	return left, right
}

// diffLivePK returns the compare key of a table.
func diffLivePK(table string) []string {
	switch table {
	case "events":
		return []string{"id", "seq"}
	case "kstr", "kdec", "kdate", "kts", "kbin":
		return []string{"k"}
	}
	return []string{"id"}
}

// diffLiveIgnored lists the columns the compare leaves out of a table.
func diffLiveIgnored(table string) []string {
	if table == "emp" {
		return []string{"updated_at"}
	}
	return nil
}

// ── helpers ──

func diffLiveExec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("fixture statement failed: %s\n  %v", s, err)
		}
	}
}

// diffLiveAdmin returns the family's administrative DSN, or skips when no
// test database answers.
func diffLiveAdmin(t *testing.T, d *diffLive) string {
	t.Helper()
	dsn := devEnv(t)[d.envKey]
	if dsn == "" {
		dsn = d.defDSN
	}
	db, err := openDB(config.DBConfig{Type: d.typ, DSN: dsn, ConnectTimeout: "3s"})
	if err != nil {
		t.Skipf("%s: %v (is the test database up? see testdata/db/README.md)", d.name, err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Skipf("%s is not reachable: %v (is the test database up? see testdata/db/README.md)", d.name, err)
	}
	return dsn
}

// diffLiveSide is one seeded database of the loop.
type diffLiveSide struct {
	dsn, schema string
	db          *sql.DB
	ph          func(i int) string
	// tables are the tables this side has.
	tables map[string]bool
}

func (d *diffLive) openSide(t *testing.T, dsn, schema string) *diffLiveSide {
	t.Helper()
	db, err := openDB(config.DBConfig{Type: d.typ, DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ph := func(i int) string { return "$" + strconv.Itoa(i) }
	if d.typ == "mysql" {
		ph = func(int) string { return "?" }
	} else if d.typ == "oracle" {
		ph = func(i int) string { return ":" + strconv.Itoa(i) }
	}
	return &diffLiveSide{dsn: dsn, schema: schema, db: db, ph: ph, tables: map[string]bool{}}
}

// seed creates the tables and inserts the rows.
func (d *diffLive) seed(t *testing.T, s *diffLiveSide, rows map[string][]row) {
	t.Helper()
	// One pinned connection runs the DDL, so a SET search_path cannot land
	// on another pooled connection than the tables.
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if d.typ == "postgres" {
		if _, err := conn.ExecContext(ctx, "SET search_path TO "+s.schema); err != nil {
			t.Fatal(err)
		}
	}
	for _, tbl := range diffLiveSeedOrder {
		if rows[tbl] == nil {
			continue // a table this side does not have at all
		}
		s.tables[tbl] = true
		if stmt := d.ddl(tbl); stmt != "" {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("fixture DDL failed: %s\n  %v", stmt, err)
			}
		}
	}
	// diffLiveTables is alphabetical; the parent has to be loaded before
	// its child.
	for _, tbl := range diffLiveSeedOrder {
		list := rows[tbl]
		if len(list) == 0 {
			continue
		}
		cols := d.cols(tbl)
		names := make([]string, len(cols))
		phs := make([]string, len(cols))
		for i, c := range cols {
			names[i] = d.ident(c)
			phs[i] = s.ph(i + 1)
		}
		q := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", d.table(s.schema, tbl), strings.Join(names, ", "), strings.Join(phs, ", "))
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range list {
			args := make([]any, len(cols))
			for i, c := range cols {
				args[i] = r[c]
			}
			if _, err := tx.ExecContext(ctx, q, args...); err != nil {
				tx.Rollback()
				t.Fatalf("seed %s %v: %v\n  %s", tbl, r, err, q)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}

func (d *diffLive) ident(name string) string {
	if d.upper {
		return `"` + strings.ToUpper(name) + `"`
	}
	if d.typ == "mysql" {
		return "`" + name + "`"
	}
	return `"` + name + `"`
}

func (d *diffLive) table(schema, table string) string {
	if d.upper {
		schema, table = strings.ToUpper(schema), strings.ToUpper(table)
	}
	return d.ident(schema) + "." + d.ident(table)
}

func (d *diffLive) tableKey(table string) string {
	s := diffLiveL
	if d.upper {
		s = strings.ToUpper(s)
	}
	return s + "." + d.plain(table)
}

func (d *diffLive) plain(table string) string {
	if d.upper {
		return strings.ToUpper(table)
	}
	return table
}

// snapshot reads whole tables: table → key → (ordered) canonical column values.
func (d *diffLive) snapshot(t *testing.T, s *diffLiveSide) map[string]map[string][]string {
	t.Helper()
	out := map[string]map[string][]string{}
	for _, tbl := range diffLiveSeedOrder {
		if !s.tables[tbl] {
			continue
		}
		cols := d.cols(tbl)
		pk := diffLivePK(tbl)
		names := make([]string, len(cols))
		for i, c := range cols {
			names[i] = d.ident(c)
		}
		order := make([]string, len(pk))
		for i, c := range pk {
			order[i] = d.ident(c)
		}
		rows, err := s.db.Query(fmt.Sprintf("SELECT %s FROM %s ORDER BY %s", strings.Join(names, ", "), d.table(s.schema, tbl), strings.Join(order, ", ")))
		if err != nil {
			t.Fatalf("read %s: %v", tbl, err)
		}
		res := map[string][]string{}
		idx := map[string]int{}
		for i, c := range cols {
			idx[c] = i
		}
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				t.Fatalf("read %s: %v", tbl, err)
			}
			canonical := make([]string, len(cols))
			key := make([]string, len(pk))
			for i := range vals {
				canonical[i] = diffLiveCanon(vals[i])
			}
			for i, c := range pk {
				key[i] = canonical[idx[c]]
			}
			res[strings.Join(key, "|")] = canonical
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("read %s: %v", tbl, err)
		}
		rows.Close()
		out[tbl] = res
	}
	return out
}

// diffLiveCanon renders a driver value so that two reads of the same stored
// value compare equal whatever the driver's representation.
func diffLiveCanon(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case []byte:
		return "hex:" + hex.EncodeToString(x)
	case time.Time:
		return "t:" + x.Format("2006-01-02T15:04:05.999999999Z07:00")
	case float32:
		return "f:" + strconv.FormatFloat(float64(x), 'g', -1, 64)
	case float64:
		return "f:" + strconv.FormatFloat(x, 'g', -1, 64)
	}
	return fmt.Sprintf("%T:%v", v, v)
}

// diffLiveEqual compares two seed values.
func diffLiveEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	switch x := a.(type) {
	case time.Time:
		y, ok := b.(time.Time)
		return ok && x.Equal(y)
	case []byte:
		y, ok := b.([]byte)
		return ok && bytes.Equal(x, y)
	case float32:
		y, ok := b.(float32)
		return ok && x == y
	}
	return reflect.DeepEqual(a, b)
}

// expect derives the counters the compare must report for a table.
func (d *diffLive) expect(tbl string, l, r []row) (onlyL, onlyR, modified int64) {
	cols := d.cols(tbl)
	ignored := map[string]bool{}
	for _, c := range diffLiveIgnored(tbl) {
		ignored[c] = true
	}
	idx := map[string]int{}
	for i, c := range cols {
		idx[c] = i
	}
	pk := diffLivePK(tbl)
	values := func(x row) []any {
		out := make([]any, len(cols))
		for i, c := range cols {
			out[i] = x[c]
		}
		return out
	}
	keyOf := func(vals []any) string {
		parts := make([]string, len(pk))
		for i, c := range pk {
			parts[i] = diffLiveCanon(vals[idx[c]])
		}
		return strings.Join(parts, "|")
	}
	rm := map[string][]any{}
	for _, x := range r {
		vals := values(x)
		rm[keyOf(vals)] = vals
	}
	lm := map[string][]any{}
	for _, x := range l {
		vals := values(x)
		lm[keyOf(vals)] = vals
	}
	for k, lv := range lm {
		rv, ok := rm[k]
		if !ok {
			onlyL++
			continue
		}
		for i := range cols {
			if !ignored[cols[i]] && !diffLiveEqual(lv[i], rv[i]) {
				modified++
				break
			}
		}
	}
	for k := range rm {
		if _, ok := lm[k]; !ok {
			onlyR++
		}
	}
	return
}

// assertTable compares a snapshot of one table with the expected one. The
// ignored columns (excluded from the compare, hence never written by an
// UPDATE) are left out.
func (d *diffLive) assertTable(t *testing.T, label, tbl string, got, want map[string][]string) {
	t.Helper()
	cols := d.cols(tbl)
	ignored := map[int]bool{}
	for i, c := range cols {
		for _, ig := range diffLiveIgnored(tbl) {
			if ig == c {
				ignored[i] = true
			}
		}
	}
	var problems []string
	for k, w := range want {
		g, ok := got[k]
		if !ok {
			problems = append(problems, fmt.Sprintf("  %s: row %q is missing", tbl, k))
			continue
		}
		for i := range w {
			if ignored[i] || i >= len(g) {
				continue
			}
			if g[i] != w[i] {
				problems = append(problems, fmt.Sprintf("  %s row %q, column %s: got %s, want %s", tbl, k, cols[i], g[i], w[i]))
			}
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			problems = append(problems, fmt.Sprintf("  %s: unexpected row %q", tbl, k))
		}
	}
	sort.Strings(problems)
	if len(problems) > 10 {
		problems = append(problems[:10], fmt.Sprintf("  … %d problems in total", len(problems)))
	}
	for _, p := range problems {
		t.Errorf("%s: %s", label, p)
	}
}

// assertAll compares the tables two sides share; a table one of them does
// not have is not part of the comparison.
func (d *diffLive) assertAll(t *testing.T, label string, gotSide *diffLiveSide, got, want map[string]map[string][]string) {
	t.Helper()
	for _, tbl := range diffLiveTables {
		if gotSide.tables[tbl] && want[tbl] != nil {
			d.assertTable(t, label, tbl, got[tbl], want[tbl])
		}
	}
}

// assertReport checks every table of a report against the fixtures.
func (d *diffLive) assertReport(t *testing.T, label string, rep *diff.Report, afterSync bool, leftRows, rightRows map[string][]row) {
	t.Helper()
	if rep.Totals.Failed != 0 {
		t.Errorf("%s: %d table(s) failed: %v", label, rep.Totals.Failed, rep.Warnings)
	}
	if len(rep.Tables) != len(diffLiveTables) {
		t.Errorf("%s: the report lists %d tables, want %d: %v", label, len(rep.Tables), len(diffLiveTables), tableKeysOf(rep))
	}
	for _, tbl := range diffLiveTables {
		s := reportTable(rep, d.tableKey(tbl))
		if s == nil {
			t.Errorf("%s: table %s is missing from the report (%v)", label, tbl, tableKeysOf(rep))
			continue
		}
		onlyL, onlyR, modified := d.expect(tbl, leftRows[tbl], rightRows[tbl])
		wantStatus := diff.StatusEqual
		if onlyL+onlyR+modified > 0 {
			wantStatus = diff.StatusDifferent
		}
		wantL, wantR := int64(len(leftRows[tbl])), int64(len(rightRows[tbl]))
		if tbl == "lonly" { // a table one side lacks is reported without counts
			wantStatus, onlyL, onlyR, modified = diff.StatusOnlyLeft, 0, 0, 0
			wantL, wantR = 0, 0
		}
		matched := wantL - onlyL - modified
		if s.Status != wantStatus || s.LeftRows != wantL || s.RightRows != wantR ||
			s.Matched != matched || s.OnlyLeft != onlyL || s.OnlyRight != onlyR || s.Modified != modified {
			t.Errorf("%s: %s = %s L=%d R=%d matched=%d onlyL=%d onlyR=%d modified=%d (error %q, warnings %v)\n    want %s L=%d R=%d matched=%d onlyL=%d onlyR=%d modified=%d",
				label, tbl, s.Status, s.LeftRows, s.RightRows, s.Matched, s.OnlyLeft, s.OnlyRight, s.Modified, s.Error, s.Warnings,
				wantStatus, wantL, wantR, matched, onlyL, onlyR, modified)
		}
		for _, is := range s.SchemaIssues {
			if is.Severity == "error" {
				t.Errorf("%s: %s has a schema issue: %s %s", label, tbl, is.Kind, is.Message)
			}
		}
		for _, w := range s.Warnings {
			t.Logf("%s: %s: %s", label, tbl, w)
		}
	}
	if s := reportTable(rep, d.tableKey("events")); s != nil && len(s.KeyColumns) != 2 {
		t.Errorf("%s: events must be keyed by its composite primary key, got %v (source %q)", label, s.KeyColumns, s.KeySource)
	}
}

func reportTable(rep *diff.Report, key string) *diff.TableSummary {
	for i := range rep.Tables {
		if strings.EqualFold(rep.Tables[i].TableKey, key) {
			return &rep.Tables[i]
		}
	}
	return nil
}

func tableKeysOf(rep *diff.Report) []string {
	out := make([]string, len(rep.Tables))
	for i := range rep.Tables {
		out[i] = rep.Tables[i].TableKey
	}
	return out
}

// diffLiveScript splits a script into its statements (comments dropped), so
// it can be executed exactly as a client of the family would.
func diffLiveScript(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var (
		out     []string
		cur     strings.Builder
		inQuote bool
	)
	flush := func() {
		s := strings.TrimSpace(cur.String())
		cur.Reset()
		if s != "" && !strings.HasPrefix(s, "--") {
			out = append(out, strings.TrimSuffix(s, ";"))
		}
	}
	text := string(raw)
	for i := 0; i < len(text); i++ {
		c := text[i]
		if !inQuote && c == '-' && strings.HasPrefix(text[i:], "--") {
			for i < len(text) && text[i] != '\n' {
				i++
			}
			continue
		}
		switch {
		case c == '\'':
			cur.WriteByte(c)
			if inQuote && i+1 < len(text) && text[i+1] == '\'' {
				cur.WriteByte('\'')
				i++
			} else {
				inQuote = !inQuote
			}
		case c == ';' && !inQuote:
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	if inQuote {
		t.Fatalf("%s: unterminated string literal", filepath.Base(path))
	}
	flush()
	return out
}

// diffLiveApply runs a script in one transaction, the way a DBA would.
func diffLiveApply(t *testing.T, s *diffLiveSide, path string) {
	t.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, stmt := range diffLiveScript(t, path) {
		switch strings.ToUpper(stmt) {
		case "BEGIN", "BEGIN WORK", "COMMIT", "START TRANSACTION":
			continue
		}
		if _, err := tx.Exec(stmt); err != nil {
			t.Fatalf("%s: statement failed: %v\n  %s", filepath.Base(path), err, stmt)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("%s: commit: %v", filepath.Base(path), err)
	}
}

// diffLiveOneFile returns the single file of a kind in a directory.
func diffLiveOneFile(t *testing.T, dir, prefix string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, prefix+"_*.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("%s: %d %s_*.sql files (%v), want exactly one", dir, len(matches), prefix, matches)
	}
	return matches[0]
}

func diffLiveCfg(t *testing.T, d *diffLive, l, r *diffLiveSide) string {
	t.Helper()
	return writeCLICfg(t, fmt.Sprintf(`metadata: { type: database }
source: { type: %s, dsn: %q, schema: %q }
target: { type: %s, dsn: %q, schema: %q }
`, d.typ, l.dsn, l.schema, d.typ, r.dsn, r.schema))
}

// diffLiveCompareRun runs `owl-migrate diff` into a directory and loads its
// report.
func diffLiveCompareRun(t *testing.T, cfgPath, dir string) *diff.Report {
	t.Helper()
	// --db= and friends reset values an earlier in-process `diff sync` left
	// behind (cobra keeps flag values between Execute calls).
	if err := runCLI(t, "diff", "-c", cfgPath, "-o", dir, "--db=", "--resume=false", "--tables=", "--where=", "--keys=",
		"--batch-size", diffLiveBatch, "--ignore", "*.updated_at", "--report", "json"); err != nil {
		t.Fatalf("owl-migrate diff: %v", err)
	}
	return diffLiveLoad(t, dir)
}

// diffLiveSyncOpts names every toggle of `diff sync`: flag values persist
// between in-process runs, so each run states all of them.
type diffLiveSyncOpts struct {
	to          string
	allowDelete bool
	dryRun      bool
	sqlOut      string
}

// diffLiveSync runs `owl-migrate diff sync`.
func diffLiveSync(t *testing.T, cfgPath, dbPath string, o diffLiveSyncOpts) {
	t.Helper()
	args := []string{"diff", "sync", "-c", cfgPath, "--db", dbPath, "--to", o.to, "--yes=true",
		"--allow-delete=" + strconv.FormatBool(o.allowDelete), "--dry-run=" + strconv.FormatBool(o.dryRun),
		"--sql-out=" + o.sqlOut, "--batch=37", "--on-error=stop", "--no-recheck=false", "--no-backup=false",
		"--disable-constraints=false", "--disable-triggers=false"}
	if err := runCLI(t, args...); err != nil {
		t.Fatalf("owl-migrate %s: %v", strings.Join(args[1:], " "), err)
	}
}

// ── the closed loop ──

func TestE2E_Diff_SyncClosedLoop(t *testing.T) {
	for i := range diffLiveDialects {
		d := &diffLiveDialects[i]
		t.Run(d.name, func(t *testing.T) { d.closedLoop(t) })
	}
}

func (d *diffLive) closedLoop(t *testing.T) {
	adminDSN := diffLiveAdmin(t, d)
	admin, err := openDB(config.DBConfig{Type: d.typ, DSN: adminDSN})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() }) // cleanups run last-in first-out
	d.drop(t, admin)                    // a leftover of an aborted run
	ls, rs := d.reset(t, admin)
	t.Cleanup(func() { d.drop(t, admin) }) // … so this runs before the admin connection closes
	ldsn, err := d.schemaDSN(adminDSN, ls)
	if err != nil {
		t.Fatal(err)
	}
	rdsn, err := d.schemaDSN(adminDSN, rs)
	if err != nil {
		t.Fatal(err)
	}
	left := d.openSide(t, ldsn, ls)
	right := d.openSide(t, rdsn, rs)
	leftRows, rightRows := d.fixtures()
	d.seed(t, left, leftRows)
	d.seed(t, right, rightRows)

	leftOrig := d.snapshot(t, left)
	rightOrig := d.snapshot(t, right)
	cfgPath := diffLiveCfg(t, d, left, right)
	run1 := t.TempDir()
	db1 := filepath.Join(run1, "diff.db")

	// 1. Compare: every table's counters are what the fixtures dictate.
	rep := diffLiveCompareRun(t, cfgPath, run1)
	if rep.Status != "DIFFERENT" {
		t.Errorf("compare status = %s, want DIFFERENT", rep.Status)
	}
	d.assertReport(t, "compare", rep, false, leftRows, rightRows)

	// 2. A dry run resolves the plan and changes nothing.
	diffLiveSync(t, cfgPath, db1, diffLiveSyncOpts{to: "right", allowDelete: true, dryRun: true})
	d.assertAll(t, "after the dry run", right, d.snapshot(t, right), rightOrig)

	// 3. Sync to the right: it equals the left on the compared columns, a
	// second compare finds no row difference, and the rollback file puts
	// the right database back exactly as it was.
	diffLiveSync(t, cfgPath, db1, diffLiveSyncOpts{to: "right", allowDelete: true})
	d.assertAll(t, "after the sync to the right", right, d.snapshot(t, right), leftOrig)
	rightAfter := map[string][]row{} // the right database now holds the left rows, except the left-only table
	for tbl, l := range leftRows {
		rightAfter[tbl] = l
	}
	rightAfter["lonly"] = nil
	d.assertReport(t, "re-compare", diffLiveCompareRun(t, cfgPath, t.TempDir()), true, leftRows, rightAfter)
	diffLiveApply(t, right, diffLiveOneFile(t, run1, "rollback_right"))
	d.assertAll(t, "after the rollback", right, d.snapshot(t, right), rightOrig)

	// 4. SQL script mode: the same statements reviewed on disk, then run by
	// hand, give the same result; its undo restores the right database.
	scripts := t.TempDir()
	diffLiveSync(t, cfgPath, db1, diffLiveSyncOpts{to: "right", allowDelete: true, sqlOut: scripts})
	d.assertAll(t, "script mode must not touch the database", right, d.snapshot(t, right), rightOrig)
	diffLiveApply(t, right, diffLiveOneFile(t, scripts, "sync_l2r"))
	d.assertAll(t, "after the SQL script", right, d.snapshot(t, right), leftOrig)
	diffLiveApply(t, right, diffLiveOneFile(t, scripts, "rollback_right"))
	d.assertAll(t, "after the script's rollback", right, d.snapshot(t, right), rightOrig)

	// 5. The other direction: the left database takes the right one's rows.
	diffLiveSync(t, cfgPath, db1, diffLiveSyncOpts{to: "left", allowDelete: true})
	d.assertAll(t, "after the sync to the left", left, d.snapshot(t, left), rightOrig)
	diffLiveApply(t, left, diffLiveOneFile(t, run1, "rollback_left"))
	d.assertAll(t, "after the left rollback", left, d.snapshot(t, left), leftOrig)
}

// diffLiveLoad loads the report of a run from its diff database.
func diffLiveLoad(t *testing.T, dir string) *diff.Report {
	t.Helper()
	store, err := diff.OpenStore(filepath.Join(dir, "diff.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rep, err := diff.LoadReport(context.Background(), store)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}
