package web

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// downloadURL appends `&token=…` to the argument it receives, so callers must
// build the COMPLETE query inside the call. Appending a parameter to the
// RETURN value glues it onto the token (`…&token=TOKENzip`) and every such
// download 401s — the artifacts-page bundle links shipped exactly this bug
// (v0.8.0): `const base = downloadURL('…?format=')` then `base + 'zip'`.
//
// The guard scans the SPA sources for both halves of that shape:
//  1. a downloadURL call whose path ends with an EMPTY parameter (`?format='`)
//     — only useful for post-call appending;
//  2. a result variable extended with a bare format suffix
//     (`+ base + 'zip'` / `bundleZip.href = bundleBase + 'zip'`).
func TestDownloadURLResultsAreNeverExtended(t *testing.T) {
	root := filepath.Join(".", "static")
	patterns := []struct {
		re   *regexp.Regexp
		what string
	}{
		{
			re:   regexp.MustCompile(`downloadURL\([^\n]*\?format='\)`),
			what: `downloadURL called with an empty "?format=" placeholder — the value would have to be appended to the returned URL (after the token)`,
		},
		{
			re:   regexp.MustCompile(`\+\s*base\s*\+\s*'(?:tar\.gz|zip)'`),
			what: `a downloadURL result named base extended with a bare format suffix — the suffix lands after &token= and the download 401s`,
		},
		{
			re:   regexp.MustCompile(`=\s*bundleBase\s*\+\s*'(?:tar\.gz|zip)'`),
			what: `a downloadURL result named bundleBase extended with a bare format suffix — the suffix lands after &token= and the download 401s`,
		},
	}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".js") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		for _, p := range patterns {
			if loc := p.re.FindIndex(raw); loc != nil {
				line := 1 + strings.Count(string(raw[:loc[0]]), "\n")
				t.Errorf("%s:%d: %s — build the full query inside the call instead: downloadURL(base + '?format=zip')", rel, line, p.what)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
