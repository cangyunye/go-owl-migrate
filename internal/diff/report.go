package diff

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"
)

// ReportFormats lists the supported report formats.
var ReportFormats = []string{"json", "csv", "html", "xlsx"}

const (
	// reportJSON etc. are the file names inside the output directory.
	reportJSON = "diff_report.json"
	reportHTML = "diff_report.html"
	reportXLSX = "diff_report.xlsx"
	reportCSV  = "diff_summary.csv"
	reportRows = "diff_rows.csv"

	// htmlRowsPerTable caps the differences embedded per table in the HTML
	// report; the full lists stay in diff.db / the CSV export.
	htmlRowsPerTable = 500
	// xlsxRowCap bounds the "Row diffs" sheet of the workbook.
	xlsxRowCap = 200000
)

// overallStatus derives the run status from the table outcomes.
func overallStatus(tables []TableSummary) string {
	var different, failed, interrupted, incomplete bool
	for i := range tables {
		switch tables[i].Status {
		case StatusDifferent, StatusOnlyLeft, StatusOnlyRight:
			different = true
		case StatusFailed:
			failed = true
		case StatusInterrupted, StatusPending:
			interrupted = true
		case StatusNoKey, StatusKeyMismatch, StatusSkipped:
			incomplete = true
		}
	}
	switch {
	case failed:
		return "FAILED"
	case interrupted:
		return "INTERRUPTED"
	case different:
		return "DIFFERENT"
	case incomplete:
		return "INCOMPLETE"
	default:
		return "EQUAL"
	}
}

// FinalizeReport stores the run identity and derives the report from the
// persisted table outcomes.
func FinalizeReport(ctx context.Context, store *Store, left, right EndpointInfo, warnings []string, started time.Time) (*Report, error) {
	tables := make([]TableSummary, 0)
	recs, err := store.ListTables(ctx)
	if err != nil {
		return nil, err
	}
	for i := range recs {
		tables = append(tables, recs[i].TableSummary)
	}
	sortTablesForReport(tables)
	lb, _ := json.Marshal(left)
	rb, _ := json.Marshal(right)
	wb, _ := json.Marshal(orEmpty(warnings))
	if err := store.SetMeta(ctx, map[string]string{
		"left": string(lb), "right": string(rb), "warnings": string(wb),
		"started_at":  started.Format(time.RFC3339),
		"finished_at": time.Now().Format(time.RFC3339),
		"duration_ms": strconv.FormatInt(time.Since(started).Milliseconds(), 10),
		"status":      overallStatus(tables),
	}); err != nil {
		return nil, err
	}
	return &Report{
		Version:     1,
		GeneratedAt: time.Now().Format(time.RFC3339),
		DurationMs:  time.Since(started).Milliseconds(),
		Status:      overallStatus(tables),
		Left:        left,
		Right:       right,
		Tables:      tables,
		Warnings:    warnings,
		Totals:      computeTotals(tables),
	}, nil
}

func sortTablesForReport(tables []TableSummary) {
	rank := map[TableStatus]int{
		StatusFailed: 0, StatusInterrupted: 1, StatusDifferent: 2, StatusOnlyLeft: 3, StatusOnlyRight: 4,
		StatusSchemaDiff: 5, StatusNoKey: 6, StatusKeyMismatch: 7, StatusSkipped: 8, StatusPending: 9, StatusEqual: 10,
	}
	sort.SliceStable(tables, func(i, j int) bool {
		if rank[tables[i].Status] != rank[tables[j].Status] {
			return rank[tables[i].Status] < rank[tables[j].Status]
		}
		return tables[i].TableKey < tables[j].TableKey
	})
}

// LoadReport reads a run back from its store (for later exports and for the
// web API).
func LoadReport(ctx context.Context, store *Store) (*Report, error) {
	meta, err := store.Meta(ctx)
	if err != nil {
		return nil, err
	}
	recs, err := store.ListTables(ctx)
	if err != nil {
		return nil, err
	}
	tables := make([]TableSummary, len(recs))
	for i := range recs {
		tables[i] = recs[i].TableSummary
	}
	sortTablesForReport(tables)
	r := &Report{Version: 1, Tables: tables, Totals: computeTotals(tables), Status: overallStatus(tables)}
	r.GeneratedAt = meta["finished_at"]
	if r.GeneratedAt == "" {
		r.GeneratedAt = meta["started_at"]
	}
	r.DurationMs, _ = strconv.ParseInt(meta["duration_ms"], 10, 64)
	if meta["status"] != "" {
		r.Status = meta["status"]
	}
	_ = json.Unmarshal([]byte(meta["left"]), &r.Left)
	_ = json.Unmarshal([]byte(meta["right"]), &r.Right)
	_ = json.Unmarshal([]byte(meta["warnings"]), &r.Warnings)
	return r, nil
}

// ReportFileName is the file a report format is written to; "" for a format
// this build does not have. "csv" names the table summary and "rows" the row
// differences — the two files the csv export writes together.
func ReportFileName(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "json":
		return reportJSON
	case "csv":
		return reportCSV
	case "rows":
		return reportRows
	case "html":
		return reportHTML
	case "xlsx":
		return reportXLSX
	}
	return ""
}

// WriteReport exports one format into dir and returns the written paths.
// csv writes two files (summary + row differences).
func WriteReport(ctx context.Context, store *Store, dir, format string) ([]string, error) {
	r, err := LoadReport(ctx, store)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create report dir: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "json":
		p, err := writeJSON(filepath.Join(dir, reportJSON), r)
		return []string{p}, err
	case "csv":
		a, err := writeSummaryCSV(filepath.Join(dir, reportCSV), r)
		if err != nil {
			return nil, err
		}
		b, err := writeRowsCSV(ctx, store, r, filepath.Join(dir, reportRows))
		return []string{a, b}, err
	case "html":
		p, err := writeHTML(ctx, store, filepath.Join(dir, reportHTML), r)
		return []string{p}, err
	case "xlsx":
		p, err := writeXLSX(ctx, store, filepath.Join(dir, reportXLSX), r)
		return []string{p}, err
	default:
		return nil, fmt.Errorf("unsupported report format %q (choose from %s)", format, strings.Join(ReportFormats, ", "))
	}
}

func writeJSON(path string, r *Report) (string, error) {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

func writeSummaryCSV(path string, r *Report) (string, error) {
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	_ = w.Write([]string{"table_key", "left_table", "right_table", "status", "key_columns", "key_source",
		"left_rows", "right_rows", "matched", "only_left", "only_right", "modified", "diff_stored", "truncated",
		"schema_issues", "warnings", "duration_ms", "error"})
	for i := range r.Tables {
		t := &r.Tables[i]
		_ = w.Write([]string{t.TableKey, t.LeftTable, t.RightTable, string(t.Status),
			strings.Join(t.KeyColumns, "|"), t.KeySource,
			strconv.FormatInt(t.LeftRows, 10), strconv.FormatInt(t.RightRows, 10), strconv.FormatInt(t.Matched, 10),
			strconv.FormatInt(t.OnlyLeft, 10), strconv.FormatInt(t.OnlyRight, 10), strconv.FormatInt(t.Modified, 10),
			strconv.FormatInt(t.DiffStored, 10), strconv.FormatBool(t.Truncated),
			jsonText(orEmpty(t.SchemaIssues)), jsonText(orEmpty(t.Warnings)),
			strconv.FormatInt(t.DurationMs, 10), t.Error})
	}
	w.Flush()
	return path, w.Error()
}

// eachStoredRow walks every stored difference of the report's tables in
// report order (the store is keyed by table).
func eachStoredRow(ctx context.Context, store *Store, r *Report, fn func(table TableSummary, rd RowDiff) error) error {
	for i := range r.Tables {
		t := r.Tables[i]
		if err := store.EachRow(ctx, t.TableKey, nil, func(rd RowDiff) error { return fn(t, rd) }); err != nil {
			return err
		}
	}
	return nil
}

func writeRowsCSV(ctx context.Context, store *Store, r *Report, path string) (string, error) {
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	_ = w.Write([]string{"table_key", "diff_type", "key_json", "diff_cols", "left_json", "right_json", "sync_status", "sync_error"})
	err = eachStoredRow(ctx, store, r, func(_ TableSummary, rd RowDiff) error {
		return w.Write([]string{rd.TableKey, string(rd.DiffType), rd.KeyJSON, strings.Join(rd.DiffCols, "|"),
			jsonText(orEmptyMap(rd.Left)), jsonText(orEmptyMap(rd.Right)), string(rd.SyncStatus), rd.SyncError})
	})
	w.Flush()
	if err != nil {
		return "", err
	}
	return path, w.Error()
}

func writeHTML(ctx context.Context, store *Store, path string, r *Report) (string, error) {
	type block struct {
		Summary TableSummary `json:"summary"`
		Rows    []RowDiff    `json:"rows"`
		More    int64        `json:"more"` // differences not embedded
	}
	blocks := make([]block, 0, len(r.Tables))
	for i := range r.Tables {
		t := r.Tables[i]
		b := block{Summary: t}
		if t.DiffStored > 0 {
			rows, total, err := store.QueryRows(ctx, RowQuery{TableKey: t.TableKey, Limit: htmlRowsPerTable})
			if err != nil {
				return "", err
			}
			b.Rows, b.More = rows, total-int64(len(rows))
		}
		blocks = append(blocks, b)
	}
	data, err := json.Marshal(struct {
		Report *Report `json:"report"`
		Tables []block `json:"tables"`
	}{r, blocks})
	if err != nil {
		return "", err
	}
	// "</script>" inside a value must not be able to close the data element.
	safe := bytes.ReplaceAll(data, []byte("<"), []byte("\\u003c"))
	var out bytes.Buffer
	out.WriteString(htmlHead)
	out.WriteString(`<script type="application/json" id="diff-data">`)
	out.Write(safe)
	out.WriteString(`</script>`)
	out.WriteString(htmlScript)
	if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

func writeXLSX(ctx context.Context, store *Store, path string, r *Report) (string, error) {
	f := excelize.NewFile()
	defer f.Close()
	if err := f.SetSheetName("Sheet1", "Summary"); err != nil {
		return "", err
	}
	head := []interface{}{"table_key", "left_table", "right_table", "status", "key_columns", "key_source",
		"left_rows", "right_rows", "matched", "only_left", "only_right", "modified", "diff_stored", "truncated", "duration_ms", "error"}
	if err := f.SetSheetRow("Summary", "A1", &head); err != nil {
		return "", err
	}
	for i := range r.Tables {
		t := &r.Tables[i]
		row := []interface{}{t.TableKey, t.LeftTable, t.RightTable, string(t.Status), strings.Join(t.KeyColumns, "|"), t.KeySource,
			t.LeftRows, t.RightRows, t.Matched, t.OnlyLeft, t.OnlyRight, t.Modified, t.DiffStored, t.Truncated, t.DurationMs, t.Error}
		cell, _ := excelize.CoordinatesToCellName(1, i+2)
		if err := f.SetSheetRow("Summary", cell, &row); err != nil {
			return "", err
		}
	}
	if _, err := f.NewSheet("Row diffs"); err != nil {
		return "", err
	}
	rhead := []interface{}{"table_key", "diff_type", "key_json", "diff_cols", "left_json", "right_json", "sync_status", "sync_error"}
	if err := f.SetSheetRow("Row diffs", "A1", &rhead); err != nil {
		return "", err
	}
	n := 0
	err := eachStoredRow(ctx, store, r, func(t TableSummary, rd RowDiff) error {
		if n >= xlsxRowCap {
			return errStop
		}
		n++
		row := []interface{}{rd.TableKey, string(rd.DiffType), rd.KeyJSON, strings.Join(rd.DiffCols, "|"),
			jsonText(orEmptyMap(rd.Left)), jsonText(orEmptyMap(rd.Right)), string(rd.SyncStatus), rd.SyncError}
		cell, _ := excelize.CoordinatesToCellName(1, n+1)
		return f.SetSheetRow("Row diffs", cell, &row)
	})
	if err != nil && err != errStop {
		return "", err
	}
	if err := f.SaveAs(path); err != nil {
		return "", err
	}
	return path, nil
}

// errStop is the sentinel that ends a row walk early.
var errStop = fmt.Errorf("stop")

// ── self-contained HTML report ──

const htmlHead = `<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>owl-migrate 数据差异报告</title>
<style>
:root{--bg:#f6f7f9;--card:#fff;--fg:#1f2328;--muted:#656d76;--line:#d0d7de;--l:#0969da;--r:#cf222e;--m:#9a6700;--ok:#1a7f37}
@media (prefers-color-scheme: dark){:root{--bg:#0d1117;--card:#161b22;--fg:#e6edf3;--muted:#8d96a0;--line:#30363d;--l:#58a6ff;--r:#f85149;--m:#d29922;--ok:#3fb950}}
*{box-sizing:border-box}body{margin:0;font:14px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif;background:var(--bg);color:var(--fg)}
main{max-width:1280px;margin:0 auto;padding:24px}h1{font-size:20px;margin:0 0 4px}
.meta{color:var(--muted);margin-bottom:16px}.kpis{display:grid;grid-template-columns:repeat(auto-fit,minmax(130px,1fr));gap:12px;margin-bottom:16px}
.kpi{background:var(--card);border:1px solid var(--line);border-radius:8px;padding:12px}.kpi b{font-size:22px;display:block}.kpi span{color:var(--muted);font-size:12px}
.bar{display:flex;gap:8px;flex-wrap:wrap;align-items:center;margin-bottom:12px}.bar input{padding:6px 10px;border:1px solid var(--line);border-radius:6px;background:var(--card);color:var(--fg);min-width:220px}
button{padding:6px 12px;border:1px solid var(--line);border-radius:6px;background:var(--card);color:var(--fg);cursor:pointer}button.on{border-color:var(--l);color:var(--l)}
table{width:100%;border-collapse:collapse;background:var(--card);border:1px solid var(--line);border-radius:8px;overflow:hidden}
th,td{padding:8px 10px;border-bottom:1px solid var(--line);text-align:left;vertical-align:top}th{color:var(--muted);font-weight:600;font-size:12px}
tr.tbl{cursor:pointer}tr.tbl:hover{background:rgba(9,105,218,.06)}td.num{text-align:right;font-variant-numeric:tabular-nums}
.badge{display:inline-block;padding:1px 8px;border-radius:10px;font-size:12px;border:1px solid var(--line)}
.DIFFERENT,.ONLY_LEFT,.ONLY_RIGHT{color:var(--r);border-color:var(--r)}.EQUAL{color:var(--ok);border-color:var(--ok)}.SCHEMA_DIFF,.NO_KEY,.KEY_MISMATCH{color:var(--m);border-color:var(--m)}.FAILED,.INTERRUPTED{color:#fff;background:var(--r);border-color:var(--r)}
.c-l{color:var(--l)}.c-r{color:var(--r)}.c-m{color:var(--m)}details{margin:0}summary{list-style:none}
.detail{padding:12px 16px;background:var(--card);border:1px solid var(--line);border-top:0}
.issues{margin:0 0 10px;padding-left:18px;color:var(--muted)}.issues li.warn{color:var(--m)}.issues li.error{color:var(--r)}
.null{color:var(--muted);font-style:italic}.pre{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;white-space:pre-wrap;word-break:break-all}
.more{color:var(--muted);padding:8px 0}
</style></head><body><main>
<h1>数据差异报告</h1><div class="meta" id="meta"></div><div class="kpis" id="kpis"></div>
<div class="bar" id="filters"><input id="q" placeholder="搜索表名 / 列名 / 主键值"></div>
<table><thead><tr><th>表</th><th>状态</th><th>比对键</th><th class="num">左库行数</th><th class="num">右库行数</th><th class="num">一致</th><th class="num">仅左库</th><th class="num">仅右库</th><th class="num">值不同</th></tr></thead><tbody id="tables"></tbody></table>
</main>
`

const htmlScript = `<script>
(function(){
var D=JSON.parse(document.getElementById('diff-data').textContent),R=D.report;
var esc=function(s){return String(s==null?'':s).replace(/[&<>"]/g,function(c){return{'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c]})};
var fmt=function(n){return Number(n||0).toLocaleString()};
var side=function(side,v){return v==null?'<span class="null">NULL</span>':'<span class="pre">'+esc(typeof v==='object'?JSON.stringify(v):String(v))+'</span>'};
document.getElementById('meta').textContent=R.generated_at+' · '+(R.left.label||'左库')+' ['+R.left.type+'] ↔ '+(R.right.label||'右库')+' ['+R.right.type+'] · 状态 '+R.status+' · 耗时 '+(R.duration_ms/1000).toFixed(1)+'s';
var K=[['表总数',R.totals.tables],['有数据差异',R.totals.different],['仅结构差异',R.totals.schema_diff],['完全一致',R.totals.equal],['值不同行',R.totals.modified_rows],['仅左库行',R.totals.only_left_rows],['仅右库行',R.totals.only_right_rows]];
document.getElementById('kpis').innerHTML=K.map(function(k){return '<div class="kpi"><b>'+fmt(k[1])+'</b><span>'+k[0]+'</span></div>'}).join('');
var F=[['all','全部'],['DIFFERENT','有差异'],['EQUAL','一致'],['SCHEMA_DIFF','仅结构'],['NO_KEY','无比对键'],['FAILED','失败'],['INTERRUPTED','未完成']],cur='all',q='';
var bar=document.getElementById('filters');
F.forEach(function(f){var b=document.createElement('button');b.textContent=f[1];b.dataset.f=f[0];b.onclick=function(){cur=f[0];render()};bar.appendChild(b)});
document.getElementById('q').oninput=function(){q=this.value.toLowerCase();render()};
function match(t){if(cur!=='all'&&t.status!==cur&&!(cur==='DIFFERENT'&&(t.status==='ONLY_LEFT'||t.status==='ONLY_RIGHT')))return false;
if(!q)return true;var b=D.tables.filter(function(x){return x.summary.table_key===t.table_key})[0];if((t.table_key+' '+t.left_table+' '+t.right_table+' '+(t.key_columns||[]).join(' ')).toLowerCase().indexOf(q)>=0)return true;
return b&&b.rows.some(function(r){return (r.key_json+' '+(r.diff_cols||[]).join(' ')+' '+JSON.stringify(r.left)+' '+JSON.stringify(r.right)).toLowerCase().indexOf(q)>=0})}
function render(){var bs=bar.querySelectorAll('button');for(var i=0;i<bs.length;i++)bs[i].className=bs[i].dataset.f===cur?'on':'';
document.getElementById('tables').innerHTML=D.tables.filter(function(b){return match(b.summary)}).map(function(b){var t=b.summary;
var cnt={EQUAL:'—',SCHEMA_DIFF:'—',NO_KEY:'—',KEY_MISMATCH:'—',FAILED:'—',INTERRUPTED:'—'}[t.status];
var nums=cnt?'<td class="num" colspan="5">'+cnt+'</td>':'<td class="num">'+fmt(t.matched)+'</td><td class="num c-l">'+fmt(t.only_left)+'</td><td class="num c-r">'+fmt(t.only_right)+'</td><td class="num c-m">'+fmt(t.modified)+'</td>';
var open=(cur==='DIFFERENT'&&t.status!=='EQUAL'&&t.status!=='SCHEMA_DIFF')?' open':'';
return '<tr class="tbl"><td><details'+open+'><summary><b>'+esc(t.table_key)+'</b><div class="meta">'+esc(t.left_table)+' ↔ '+esc(t.right_table||'')+'</div></summary>'+
'<div class="detail">'+issues(t)+rows(b)+'</div></details></td><td><span class="badge '+t.status+'">'+t.status+'</span></td><td class="pre">'+esc((t.key_columns||[]).join(', '))+'</td>'+ (t.status==='NO_KEY'||t.status==='KEY_MISMATCH'?'<td class="num">'+fmt(t.left_rows)+'</td><td class="num">'+fmt(t.right_rows)+'</td>'+nums : nums) +'</tr>'}).join('')}
function issues(t){var out=(t.schema_issues||[]).map(function(i){return '<li class="'+esc(i.severity)+'">'+esc(i.kind)+(i.column?' · '+esc(i.column):'')+' — '+esc(i.message)+(i.left||i.right?' <span class="pre">['+esc(i.left)+' ↔ '+esc(i.right)+']</span>':'')+'</li>'}).concat((t.warnings||[]).map(function(w){return '<li class="warn">'+esc(w)+'</li>'}));
return out.length?'<ul class="issues">'+out.join('')+'</ul>':''}
function rows(b){if(!b.rows.length)return '<div class="more">未存储行级差异'+(b.summary.truncated?'（已达到单表差异上限）':'')+'</div>';
var cols={};b.rows.forEach(function(r){Object.keys(r.left||{}).forEach(function(c){cols[c]=1});Object.keys(r.right||{}).forEach(function(c){cols[c]=1})});cols=Object.keys(cols);
return '<table><thead><tr><th>类型</th><th>主键</th>'+cols.map(function(c){return '<th>'+esc(c)+'</th>'}).join('')+'</tr></thead><tbody>'+
b.rows.map(function(r){return '<tr><td><span class="badge '+r.diff_type+'">'+r.diff_type+'</span></td><td class="pre">'+esc(r.key_json)+'</td>'+cols.map(function(c){var d=(r.diff_cols||[]).indexOf(c)>=0;
var v=r.diff_type==='MODIFIED'?'<span class="c-l">'+side('l',r.left[c])+'</span><br><span class="c-r">'+side('r',r.right[c])+'</span>':side('',r.left[c]!==undefined?r.left[c]:r.right[c]);
return '<td'+(d?' style="background:rgba(9,105,218,.08)"':'')+'>'+v+'</td>'}).join('')+'</tr>'}).join('')+'</tbody></table>'+(b.more>0?'<div class="more">另有 '+fmt(b.more)+' 条差异未嵌入，完整清单见 diff.db 或 CSV/XLSX 导出</div>':'')}
render()})();
</script></body></html>
`
