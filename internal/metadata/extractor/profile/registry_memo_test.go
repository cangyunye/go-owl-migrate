package profile

import "testing"

// The resolved-profile memo must hand out defensive clones (callers mutate the
// result freely) and be invalidated by any layer write, so a fresh Resolve
// reflects the new layer instead of a stale memo entry.
func TestRegistryResolveMemo(t *testing.T) {
	r := NewRegistry()
	r.SetBuiltins([]*Profile{{Name: "base", Family: "mysql"}})

	p1, err := r.Resolve("base")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	p1.Family = "oracle" // mutate the returned clone

	p2, err := r.Resolve("base")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if p2.Family != "mysql" {
		t.Errorf("Resolve must return defensive clones; memo leaked mutation %q", p2.Family)
	}

	// Layer write invalidates the memo: the override becomes visible.
	r.PutUserProfile(&Profile{Name: "base", Family: "postgres", BuiltinBase: true})
	p3, err := r.Resolve("base")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if p3.Family != "postgres" {
		t.Errorf("layer write must invalidate memo, got family %q", p3.Family)
	}
}

// A draft whose extends chain self-references must be rejected — the visiting
// key used to carry a "draft:" prefix, letting A→B→A escape cycle detection.
func TestRegistryResolveDraftCycle(t *testing.T) {
	r := NewRegistry()
	r.SetUserProfiles([]*Profile{{Name: "a", Family: "mysql", Extends: "b"}, {Name: "b", Family: "mysql", Extends: "a"}})
	if _, err := r.ResolveDraft(&Profile{Name: "a", Family: "mysql", Extends: "b"}); err == nil {
		t.Error("draft extending into an existing cycle must be rejected")
	}
}
