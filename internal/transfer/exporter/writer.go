package exporter

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/simplifiedchinese"

	"github.com/cangyunye/go-owl-migrate/internal/generator"
)

// excelizeOpenFile is a variable so tests can override it.
var excelizeOpenFile = excelize.OpenFile

// ExportWriter writes exported table data in a specific format.
type ExportWriter interface {
	// WriteHeader writes the column headers (if applicable for the format).
	WriteHeader(columns []ColumnInfo) error
	// WriteRow writes a single data row.
	WriteRow(row []any, columns []ColumnInfo) error
	// Close flushes and closes the output file.
	Close() error
	// OutputFile returns the path to the written file.
	OutputFile() string
}

// ── CSV Writer ──

type csvWriter struct {
	path              string
	delim             string
	quote             string
	escape            string
	nullRep           string
	term              string
	header            bool
	enc               *encoding.Encoder
	nullOverrides     map[string]string
	emptyStringToNull bool
	f                 *os.File
	first             bool
}

func (w *csvWriter) WriteHeader(columns []ColumnInfo) error {
	f, err := os.Create(w.path)
	if err != nil {
		return fmt.Errorf("create CSV: %w", err)
	}
	w.f = f
	if w.header && len(columns) > 0 {
		header := make([]string, len(columns))
		for i, col := range columns {
			header[i] = col.Name
		}
		return w.writeLine(w.csvLine(header))
	}
	return nil
}

func (w *csvWriter) WriteRow(row []any, columns []ColumnInfo) error {
	vals := make([]string, len(row))
	for i, v := range row {
		vals[i] = w.formatValue(v, columns[i])
	}
	return w.writeLine(w.csvLine(vals))
}

func (w *csvWriter) Close() error {
	if w.f != nil {
		return w.f.Close()
	}
	return nil
}

func (w *csvWriter) OutputFile() string { return w.path }

func (w *csvWriter) formatValue(v any, col ColumnInfo) string {
	if v == nil {
		return w.nullMarkerFor(col.Name)
	}
	var s string
	switch t := v.(type) {
	case []byte:
		if isBinaryType(col.TypeName) {
			s = fmt.Sprintf("%x", t)
		} else {
			s = string(t)
		}
	case time.Time:
		s = formatTimeValue(t, col, true)
	case string:
		s = t
	default:
		s = fmt.Sprintf("%v", v)
	}
	if w.emptyStringToNull && s == "" {
		return w.nullMarkerFor(col.Name)
	}
	needsQuote := strings.Contains(s, w.delim) ||
		strings.Contains(s, w.quote) ||
		strings.Contains(s, "\n") ||
		strings.Contains(s, "\r")
	if needsQuote {
		q := w.quote
		if w.escape != "" {
			s = strings.ReplaceAll(s, w.escape, w.escape+w.escape)
			s = strings.ReplaceAll(s, q, w.escape+q)
		} else {
			s = strings.ReplaceAll(s, q, q+q)
		}
		s = q + s + q
	}
	return s
}

func (w *csvWriter) nullMarkerFor(colName string) string {
	if m, ok := w.nullOverrides[colName]; ok {
		return m
	}
	return w.nullRep
}

// formatTimeValue renders a time.Time for one exported column: the compact
// CSV form (yyyyMMddHHmmss) or the SQL text form (yyyy-MM-dd HH:mm:ss).
//
// Sub-second digits are kept, trailing zeros trimmed the way databases print
// them (.123456, .5). Cut to seconds, a table keyed by a TIMESTAMP lost all
// but one key value — 257 distinct keys became 20240615083000 — and the
// migration reported a clean success. Whole seconds keep the historical
// form unchanged.
//
// A column that stores a zone (TIMESTAMP WITH TIME ZONE, timestamptz, …)
// keeps the value's offset, so it reads back as the same instant and the
// same wall clock. A zone-less column drops whatever location the driver
// happened to attach — go-ora reports in UTC, the agent sidecar in the JVM
// zone — and keeps only its wall clock.
func formatTimeValue(t time.Time, col ColumnInfo, compact bool) string {
	layout := "2006-01-02 15:04:05"
	if compact {
		layout = "20060102150405"
	}
	if t.Nanosecond() != 0 {
		layout += ".999999999"
	}
	if isZonedTimestamp(col.TypeName) {
		layout += "-07:00"
	}
	return t.Format(layout)
}

// isZonedTimestamp reports whether a column type stores a time zone: the
// catalog spellings (… WITH TIME ZONE / … WITH LOCAL TIME ZONE), go-ora's
// runtime names (TimeStampTZ_DTY, TimeStampLTZ_DTY) and PostgreSQL's
// timestamptz.
func isZonedTimestamp(typeName string) bool {
	up := strings.ToUpper(strings.TrimSpace(typeName))
	return strings.Contains(up, "TIME ZONE") ||
		strings.HasPrefix(up, "TIMESTAMPTZ") ||
		up == "TIMESTAMPLTZ_DTY"
}

func (w *csvWriter) writeLine(line string) error {
	if w.enc != nil {
		b, err := w.enc.Bytes([]byte(line))
		if err != nil {
			return err
		}
		_, err = w.f.Write(b)
		return err
	}
	_, err := w.f.WriteString(line)
	return err
}

func encodingByName(name string) encoding.Encoding {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "GBK", "GB2312", "GB18030":
		return simplifiedchinese.GBK
	case "LATIN1", "ISO-8859-1":
		return charmap.ISO8859_1
	case "LATIN9", "ISO-8859-15":
		return charmap.ISO8859_15
	case "WINDOWS-1252":
		return charmap.Windows1252
	default:
		return nil
	}
}

func (w *csvWriter) csvLine(vals []string) string {
	return strings.Join(vals, w.delim) + w.term
}

// ── SQL Writer ──

type sqlWriter struct {
	path       string
	schema     string
	table      string
	quoter     func(string) string
	dialect    string
	nullMarker string
	batchSize  int
	f          *os.File
	cols       []string
	rows       []string
	started    bool // whether COMMIT has been written (to avoid double COMMIT in Close)
}

func (w *sqlWriter) WriteHeader(columns []ColumnInfo) error {
	f, err := os.Create(w.path)
	if err != nil {
		return fmt.Errorf("create SQL file: %w", err)
	}
	w.f = f
	w.cols = make([]string, len(columns))
	for i, col := range columns {
		w.cols[i] = w.quoter(col.Name)
	}
	w.rows = nil
	return nil
}

func (w *sqlWriter) WriteRow(row []any, columns []ColumnInfo) error {
	vals := make([]string, len(row))
	for i, v := range row {
		if v == nil {
			vals[i] = "NULL"
			continue
		}
		var s string
		switch t := v.(type) {
		case []byte:
			// MySQL-family drivers hand back text, DECIMAL and date columns as
			// []byte; %v would print the Go slice literal instead of the value.
			if i < len(columns) && isBinaryType(columns[i].TypeName) {
				s = fmt.Sprintf("%x", t)
			} else {
				s = string(t)
			}
		case time.Time:
			col := ColumnInfo{}
			if i < len(columns) {
				col = columns[i]
			}
			s = formatTimeValue(t, col, false)
		default:
			s = fmt.Sprintf("%v", v)
		}
		vals[i] = generator.FormatSQLValue(s, w.nullMarker, w.dialect)
	}
	w.rows = append(w.rows, strings.Join(vals, ", "))

	if len(w.rows) >= w.batchSize {
		return w.flushBatch()
	}
	return nil
}

func (w *sqlWriter) Close() error {
	if w.f == nil {
		return nil
	}
	// Flush remaining rows
	if len(w.rows) > 0 {
		if err := w.flushBatch(); err != nil {
			w.f.Close()
			return err
		}
	}
	return w.f.Close()
}

func (w *sqlWriter) OutputFile() string { return w.path }

func isMySQLWriterDialect(d string) bool {
	switch strings.ToLower(strings.TrimSpace(d)) {
	case "mysql", "mariadb", "goldendb", "goldendb-mysql", "oceanbase", "oceanbase-mysql":
		return true
	}
	return false
}

func (w *sqlWriter) flushBatch() error {
	if len(w.rows) == 0 {
		return nil
	}

	write := func(s string) {
		w.f.WriteString(s + "\n")
	}

	// Always write BEGIN for non-MySQL batches
	if !isMySQLWriterDialect(w.dialect) {
		write("BEGIN;")
		write("")
	}

	colList := strings.Join(w.cols, ", ")
	write(fmt.Sprintf("INSERT INTO %s.%s (%s)",
		w.quoter(w.schema), w.quoter(w.table), colList))
	write("VALUES")

	for i, row := range w.rows {
		comma := ","
		if i == len(w.rows)-1 {
			comma = ";"
		}
		write(fmt.Sprintf("  (%s)%s", row, comma))
	}
	write("")

	// COMMIT after batch for non-MySQL
	if !isMySQLWriterDialect(w.dialect) {
		write("COMMIT;")
		write("")
	}

	w.rows = nil
	w.started = true
	return nil
}

// ── XLSX Writer ──

type xlsxWriter struct {
	path   string
	schema string
	table  string
	f      *excelize.File
	sheet  string
	rowIdx int
}

func (w *xlsxWriter) WriteHeader(columns []ColumnInfo) error {
	w.f = excelize.NewFile()
	w.sheet = w.table
	// Rename default sheet
	w.f.SetSheetName("Sheet1", w.sheet)
	for i, col := range columns {
		cell, _ := excelize.CoordinatesToCellName(i+1, 1)
		w.f.SetCellValue(w.sheet, cell, col.Name)
	}
	w.rowIdx = 2
	return nil
}

func (w *xlsxWriter) WriteRow(row []any, columns []ColumnInfo) error {
	for i, v := range row {
		cell, _ := excelize.CoordinatesToCellName(i+1, w.rowIdx)
		if v == nil {
			w.f.SetCellValue(w.sheet, cell, "")
		} else {
			w.f.SetCellValue(w.sheet, cell, v)
		}
	}
	w.rowIdx++
	return nil
}

func (w *xlsxWriter) Close() error {
	if w.f == nil {
		return nil
	}
	return w.f.SaveAs(w.path)
}

func (w *xlsxWriter) OutputFile() string { return w.path }
