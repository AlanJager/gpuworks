package app

import (
	"regexp"
	"testing"
)

// Request ids are unique across server starts and cluster members: each
// access log draws its own random prefix, so two starts never name two
// requests alike even though both count from 1 (ADR 0104 decision 1).
func TestRequestIDsDifferAcrossStarts(t *testing.T) {
	shape := regexp.MustCompile(`^r[0-9a-f]{8}-[0-9]+$`)
	first, second := newRequestIDs(), newRequestIDs()
	a, b := first.next(), second.next()
	if !shape.MatchString(a) || !shape.MatchString(b) || len(a) > 128 {
		t.Fatalf("ids %q and %q, want r<8 hex>-<n> within 128 bytes", a, b)
	}
	if first.prefix == second.prefix {
		t.Fatalf("two starts drew the same prefix %q", first.prefix)
	}
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		for _, id := range []string{first.next(), second.next()} {
			if seen[id] {
				t.Fatalf("id %q given twice", id)
			}
			seen[id] = true
		}
	}
}
