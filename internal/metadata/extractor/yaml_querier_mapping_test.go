package extractor

import (
	"testing"

	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor/profile"
)

// A configured default is already the final value: non_empty_yes must not
// turn it into YES. This regression made every PostgreSQL column look like
// an identity column and produced AUTO_INCREMENT on every column in
// PostgreSQL -> MySQL DDL.
func TestGetMappedStringDefaultNotTransformed(t *testing.T) {
	m := map[string]profile.FieldMap{
		"is_identity": {Col: "identity_generation", Transform: "non_empty_yes", Default: "NO"},
	}

	cases := []struct {
		name string
		row  map[string]any
		want string
	}{
		{"column present with value", map[string]any{"identity_generation": "ALWAYS"}, "YES"},
		{"column present but NULL", map[string]any{"identity_generation": nil}, "NO"},
		{"column absent", map[string]any{}, "NO"},
	}
	for _, tc := range cases {
		if got := getMappedString(tc.row, m, "is_identity", "NO"); got != tc.want {
			t.Errorf("%s: getMappedString = %q, want %q", tc.name, got, tc.want)
		}
	}
}
