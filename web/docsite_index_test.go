package web

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// docsExcluded lists docs/ subtrees that are working material or non-markdown
// assets rather than portal pages (mirrors scripts/stage-docsite.sh).
var docsExcluded = []string{"superpowers/", "diagrams/"}

var docsiteIndexPath = regexp.MustCompile(`\{ path:"([^"]+)"`)

func docsiteIndex(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "docs-site", "index.html"))
	if err != nil {
		t.Fatalf("read docs-site/index.html: %v", err)
	}
	var paths []string
	for _, m := range docsiteIndexPath.FindAllStringSubmatch(string(raw), -1) {
		paths = append(paths, filepath.ToSlash(m[1]))
	}
	if len(paths) == 0 {
		t.Fatal("no DOCS entries found in docs-site/index.html")
	}
	return paths
}

// The portal's DOCS index and the docs/ tree must agree: an indexed path with
// no file is a 404 in the portal, and a document missing from the index can
// never be opened from it.
func TestDocsiteIndexMatchesDocsTree(t *testing.T) {
	root := filepath.Join("..")
	indexed := map[string]bool{}
	var duplicates []string
	for _, p := range docsiteIndex(t) {
		if indexed[p] {
			duplicates = append(duplicates, p)
		}
		indexed[p] = true
	}
	if len(duplicates) > 0 {
		t.Errorf("duplicate DOCS entries: %s", strings.Join(duplicates, ", "))
	}

	var unindexed []string
	err := filepath.WalkDir(filepath.Join(root, "docs"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}
		rel, err := filepath.Rel(filepath.Join(root, "docs"), path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		for _, ex := range docsExcluded {
			if strings.HasPrefix(rel, ex) {
				return nil
			}
		}
		if !indexed[rel] {
			unindexed = append(unindexed, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk docs/: %v", err)
	}
	var missing []string
	for p := range indexed {
		if _, err := os.Stat(filepath.Join(root, "docs", filepath.FromSlash(p))); err != nil {
			missing = append(missing, p)
		}
	}
	sort.Strings(missing)
	sort.Strings(unindexed)
	if len(missing) > 0 {
		t.Errorf("DOCS index points at files that do not exist under docs/ (fix docs-site/index.html):\n  %s",
			strings.Join(missing, "\n  "))
	}
	if len(unindexed) > 0 {
		t.Errorf("markdown docs missing from the DOCS index in docs-site/index.html (add a { path: ... } entry):\n  %s",
			strings.Join(unindexed, "\n  "))
	}
}

// Release and CI builds embed the staged portal. Every indexed page must then
// be part of the embedded filesystem: a staging pass that copied only the
// top-level docs/*.md turned every docs/<subdir>/… link into a 404.
func TestEmbeddedDocsiteCoversPortalIndex(t *testing.T) {
	entries, err := fs.ReadDir(FS, "docsite/docs")
	if err != nil {
		t.Fatalf("read embedded docsite/docs: %v", err)
	}
	if len(entries) <= 1 {
		t.Skip("docs not staged for this build; run scripts/stage-docsite.sh")
	}
	for _, p := range docsiteIndex(t) {
		if _, err := fs.ReadFile(FS, "docsite/docs/"+p); err != nil {
			t.Errorf("portal entry %q is not embedded (staging missed it): %v", p, err)
		}
	}
}
