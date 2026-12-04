package profile

import "testing"

// Regression for the placeholder rewrite bug: renumbering broke deliberately
// reused placeholders (WHERE a = $1 OR b = $1 became $1 … $2 → "bind
// parameter count mismatch" at run time) and PlaceholderCount counted
// :N/$N tokens inside string literals ('12:00:00').
func TestRewritePlaceholdersPreservesReuse(t *testing.T) {
	cases := []struct {
		name, in, style, want string
	}{
		{"same style passthrough", "WHERE a = $1 OR b = $1", "$N", "WHERE a = $1 OR b = $1"},
		{"same style oracle passthrough", "WHERE a = :1 OR b = :1", ":N", "WHERE a = :1 OR b = :1"},
		{"cross style keeps numbers", "WHERE a = :1 OR b = :2 AND c = :1", "$N", "WHERE a = $1 OR b = $2 AND c = $1"},
		{"question mark renumbers", "WHERE a = :1 OR b = :1", "?", "WHERE a = ? OR b = ?"},
		{"literal timestamps untouched", "WHERE t > '12:00:00' AND a = :1", ":N", "WHERE t > '12:00:00' AND a = :1"},
		{"literal with dollar untouched", "SELECT '$1' FROM dual WHERE a = :1", ":N", "SELECT '$1' FROM dual WHERE a = :1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RewritePlaceholders(tc.in, tc.style); got != tc.want {
				t.Errorf("RewritePlaceholders(%q, %q) = %q, want %q", tc.in, tc.style, got, tc.want)
			}
		})
	}
}

func TestPlaceholderCountQuotesAndReuse(t *testing.T) {
	cases := []struct {
		name, in string
		want     int
	}{
		{"literal time not counted", "WHERE t > '12:00:00'", 0},
		{"reused pg bind", "WHERE a = $1 OR b = $1", 1},
		{"sparse max wins", "WHERE a = $3", 3},
		{"oracle binds", "WHERE a = :1 AND b = :2", 2},
		{"question marks", "a = ? AND b = ?", 2},
		{"escaped quote literal", "WHERE s = 'it''s $9' AND a = $1", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := PlaceholderCount(tc.in); got != tc.want {
				t.Errorf("PlaceholderCount(%q) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}
