package diff

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A run writes one script per direction ("sync", the statements in the
// order they are applied) and one undo file per destination side
// ("rollback"). Both cover every table: with foreign keys the order across
// tables matters as much as the order within one.
type scriptFile struct {
	path   string
	kind   string
	family string
	// dir is the direction of a script; of a rollback file it is the
	// direction whose destination the file undoes.
	dir Direction
	// side is the destination a rollback file undoes.
	side Side
	// restores are the table-level guards the script has to enable again
	// at its end, last disabled first.
	restores []string
}

// guardedTable is a table a run writes to.
type guardedTable struct {
	ep            *Endpoint
	schema, table string
}

// file returns the run's output file of a kind for a group.
func (x *syncer) file(g *group, kind string) *scriptFile {
	return x.fileFor(kind, g.dir, g.dst.Family)
}

// fileFor returns the run's output file of a kind, creating it with its
// header on first use. A creation failure is kept and reported by
// writeLines, so no caller has to handle it on every call.
func (x *syncer) fileFor(kind string, dir Direction, family string) *scriptFile {
	key, name := "sync:"+string(dir), string(dir)
	if kind == "rollback" {
		name = dir.Destination().String()
		key = "rollback:" + name
	}
	if f, ok := x.files[key]; ok {
		return f
	}
	f := &scriptFile{kind: kind, family: family, dir: dir, path: x.newPath(kind, name), side: dir.Destination()}
	var header []string
	if kind == "sync" {
		header = []string{
			fmt.Sprintf("-- owl-migrate diff sync · direction %s · generated %s", dir, x.stamp),
			"-- Statements for the " + name + " database, in the order the sync",
			"-- applies them: deletes child → parent, updates, inserts parent → child.",
		}
	} else {
		// The order the statements arrive in is the one they are durably
		// written in; a finished run has the file reversed and this header
		// replaced.
		header = []string{
			fmt.Sprintf("-- owl-migrate diff sync · rollback · generated %s", x.stamp),
			"-- Undo of what this run applied to the " + name + " database.",
			"-- UNFINISHED RUN: the statements are in application order, one batch",
			"-- at a time. Execute this file from the bottom up.",
		}
	}
	header = append(header, scriptPreamble(family, &x.cfg)...)
	x.files[key] = f
	if err := x.create(f, header); err != nil {
		x.fileErr = err
	}
	return f
}

// newPath is where the run's file of a kind goes. Scripts go to SQLOut;
// undo files go there too, or next to the diff database.
func (x *syncer) newPath(kind, name string) string {
	dir := strings.TrimSpace(x.req.SQLOut)
	if kind == "rollback" && dir == "" {
		dir = x.rollbackDir
	}
	return filepath.Join(dir, fmt.Sprintf("%s_%s_%s.sql", kind, name, x.stamp))
}

// create opens a new file with its header. The stamp tells runs apart; a
// second run within the same second gets a numbered name.
func (x *syncer) create(f *scriptFile, header []string) error {
	if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
		return err
	}
	base := strings.TrimSuffix(f.path, ".sql")
	path := f.path
	var (
		fh  *os.File
		err error
	)
	for n := 1; ; n++ {
		fh, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil || !errors.Is(err, fs.ErrExist) || n >= 1000 {
			break
		}
		path = fmt.Sprintf("%s_%d.sql", base, n)
	}
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	f.path = path
	w := bufio.NewWriter(fh)
	for _, l := range header {
		fmt.Fprintln(w, l)
	}
	if err := w.Flush(); err != nil {
		fh.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := fh.Close(); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// writeLines appends statements or comment lines to one of the run's files.
func (x *syncer) writeLines(f *scriptFile, lines []string) error {
	if x.fileErr != nil {
		return x.fileErr
	}
	fh, err := os.OpenFile(f.path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("write %s: %w", f.path, err)
	}
	w := bufio.NewWriter(fh)
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
	if err := w.Flush(); err != nil {
		fh.Close()
		return fmt.Errorf("write %s: %w", f.path, err)
	}
	if err := fh.Close(); err != nil {
		return fmt.Errorf("write %s: %w", f.path, err)
	}
	return nil
}

// syncSection starts the block of a (table, operation) in a script: a
// heading, and on the table's first block the table-level guards the
// request asked for (the other families guard the whole session in the
// header). Their undo closes the script.
func (x *syncer) syncSection(ctx context.Context, g *group) error {
	if x.fileErr != nil {
		return x.fileErr
	}
	f := x.file(g, "sync")
	table := f.path + "|" + g.schema + "." + g.table
	if !x.sections[table] {
		x.sections[table] = true
		if x.cfg.DisableConstraints || x.cfg.DisableTriggers {
			switch g.dst.Family {
			case "oracle", "postgres":
				disable, enable := guardStatements(ctx, g.dst.DB, g.dst, g.schema, g.table, &x.cfg)
				if err := x.writeLines(f, disable); err != nil {
					return err
				}
				f.restores = append(enable, f.restores...)
			}
		}
	}
	if x.sections[table+"|"+g.op] {
		return nil
	}
	x.sections[table+"|"+g.op] = true
	return x.writeLines(f, []string{"", fmt.Sprintf("-- %s · %s (%s)", g.tbl.rec.TableKey, g.op, g.dir)})
}

// finalize closes the run's files. A finished run gets rollback files in
// the reverse of the application order, so they execute top to bottom; an
// interrupted run leaves them as written (their header says bottom to top).
func (x *syncer) finalize(ctx context.Context, complete bool) error {
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var errs []error
	for _, f := range x.files {
		if f.kind != "rollback" {
			closing := slices.Clone(f.restores)
			if !complete {
				closing = append(closing, "-- The run stopped here: not every statement was written.")
			}
			if err := x.writeLines(f, append(closing, scriptClosing(f.family, &x.cfg)...)); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if !complete {
			continue
		}
		name := f.side.String()
		prelude, closing := x.rollbackGuards(fctx, f.side, f.family)
		header := []string{
			fmt.Sprintf("-- owl-migrate diff sync · rollback · generated %s", x.stamp),
			"-- Undo of what this run applied to the " + name + " database.",
			"-- Execute from top to bottom: the statements are in the exact",
			"-- reverse of the application order.",
		}
		header = append(header, scriptPreamble(f.family, &x.cfg)...)
		closing = append(closing, scriptClosing(f.family, &x.cfg)...)
		if err := reverseSQLFile(f.path, header, prelude, closing); err != nil {
			errs = append(errs, fmt.Errorf("%s keeps the application order (execute it from the bottom up): %w", f.path, err))
		}
	}
	return errors.Join(errs...)
}

// rollbackGuards lists the statements that relax a destination for its
// rollback file, and the ones that restore it. They mirror the guards of
// the sync, since the undo hits the same constraints and triggers.
func (x *syncer) rollbackGuards(ctx context.Context, side Side, family string) (disable, enable []string) {
	if !x.cfg.DisableConstraints && !x.cfg.DisableTriggers {
		return nil, nil
	}
	switch family {
	case "oracle", "postgres": // the others guard the session in the preamble
	default:
		return nil, nil
	}
	seen := map[string]bool{}
	for _, t := range x.synced[side] {
		d, e := guardStatements(ctx, t.ep.DB, t.ep, t.schema, t.table, &x.cfg)
		for _, s := range d {
			if !seen[s] {
				seen[s] = true
				disable = append(disable, s)
			}
		}
		enable = append(e, enable...) // restored in the reverse order
	}
	return disable, enable
}

// scriptPreamble lists the statements a script of the family starts with:
// the session settings its literals assume, and the session-wide guards the
// request asked for.
func scriptPreamble(family string, cfg *SyncConfig) []string {
	var out []string
	switch family {
	case "mysql":
		out = append(out, "-- Text is escaped for the default sql_mode (backslash escapes on).")
		if cfg.DisableConstraints {
			out = append(out, "SET FOREIGN_KEY_CHECKS = 0;")
		}
	case "postgres":
		// The bytea and text literals are written for this setting.
		out = append(out, "SET standard_conforming_strings = on;")
	case "sqlite3":
		if cfg.DisableConstraints {
			out = append(out, "PRAGMA foreign_keys = OFF;")
		}
	}
	return out
}

// scriptClosing lists the statements a script of the family ends with.
func scriptClosing(family string, cfg *SyncConfig) []string {
	var out []string
	switch family {
	case "mysql":
		if cfg.DisableConstraints {
			out = append(out, "SET FOREIGN_KEY_CHECKS = 1;")
		}
	case "sqlite3":
		if cfg.DisableConstraints {
			out = append(out, "PRAGMA foreign_keys = ON;")
		}
	case "oracle":
		out = append(out, "COMMIT;")
	}
	return out
}

// transactionWords are the statements that wrap a batch of a script in a
// transaction. An Oracle script only commits after each batch: a bare BEGIN
// is not a SQL statement there.
func transactionWords(family string) (begin, commit string) {
	switch family {
	case "oracle":
		return "", "COMMIT;"
	case "mysql":
		return "START TRANSACTION;", "COMMIT;"
	default:
		return "BEGIN;", "COMMIT;"
	}
}

// reverseSQLFile rewrites a rollback file with its statements in the
// reverse order, under the given header and between the prelude and the
// closing statements. A file without statements is removed. The file is
// indexed by byte offsets, so a large rollback costs no more memory than
// its statement list.
func reverseSQLFile(path string, header, prelude, closing []string) error {
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	spans, err := statementSpans(src)
	if err != nil {
		src.Close()
		return err
	}
	// Windows refuses to delete or replace a file while any handle is open,
	// so the source must be closed before the remove/rename below. The old
	// defer left it open and every completed rollback file stayed in
	// application order ("UNFINISHED RUN ... bottom up").
	if len(spans) == 0 {
		src.Close()
		return os.Remove(path) // nothing was applied to this side
	}
	tmp := path + ".tmp"
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		src.Close()
		return err
	}
	defer os.Remove(tmp) // no-op once renamed
	w := bufio.NewWriterSize(dst, 1<<20)
	for _, l := range append(slices.Clone(header), prelude...) {
		fmt.Fprintln(w, l)
	}
	for i := len(spans) - 1; i >= 0; i-- {
		if _, err := src.Seek(spans[i][0], io.SeekStart); err != nil {
			dst.Close()
			src.Close()
			return err
		}
		if _, err := io.CopyN(w, src, spans[i][1]-spans[i][0]); err != nil {
			dst.Close()
			src.Close()
			return err
		}
		fmt.Fprintln(w)
	}
	for _, l := range closing {
		fmt.Fprintln(w, l)
	}
	if err := w.Flush(); err != nil {
		dst.Close()
		src.Close()
		return err
	}
	if err := dst.Sync(); err != nil {
		dst.Close()
		src.Close()
		return err
	}
	if err := dst.Close(); err != nil {
		src.Close()
		return err
	}
	if err := src.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// statementSpans indexes the byte ranges of the statements of a file: the
// header comment lines are skipped, every statement ends at the ";" outside
// string literals. A literal may span lines; a quote is escaped by doubling.
func statementSpans(src *os.File) ([][2]int64, error) {
	br := bufio.NewReader(src)
	var body int64
	for {
		line, err := br.ReadString('\n')
		if err != nil || !strings.HasPrefix(line, "--") {
			break // the first line that is not a header comment
		}
		body += int64(len(line))
	}
	if _, err := src.Seek(body, io.SeekStart); err != nil {
		return nil, err
	}
	var spans [][2]int64
	var start int64 = -1
	inQuote, closing := false, false // closing: the last char was a quote that may end the literal
	buf := make([]byte, 64<<10)
	base := body
	for {
		n, err := src.Read(buf)
		for i, c := range buf[:n] {
			pos := base + int64(i)
			if inQuote {
				if closing {
					inQuote = false // the quote before this character ended the literal
				} else {
					if c == '\'' {
						closing = true
					}
					continue
				}
			}
			switch c {
			case '\'':
				inQuote, closing = true, false
			case ';':
				if start >= 0 {
					spans = append(spans, [2]int64{start, pos + 1})
				}
				start = -1
			default:
				if start < 0 && c > ' ' {
					start = pos
				}
			}
		}
		base += int64(n)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}
	if inQuote {
		return nil, fmt.Errorf("unterminated string literal")
	}
	return spans, nil
}
