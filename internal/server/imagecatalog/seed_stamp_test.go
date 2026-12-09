package imagecatalog

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/imagecatalog/manifest"
)

// TestEmbeddedSeedIsTheStampedOneWhenBuiltThroughTheScript checks the seed
// this test binary embeds, either way it was built:
//
//   - through scripts/seed_catalog.sh (make test-seed-catalog-build), which
//     exports SEED_IMAGE_CATALOG: the embedded seed is that stamped file byte
//     for byte, which is what the release binaries and gpuworks-dist embed;
//   - with plain go test: the embedded seed is the checked-in, unstamped one,
//     and Seed names it with a development version.
func TestEmbeddedSeedIsTheStampedOneWhenBuiltThroughTheScript(t *testing.T) {
	if path := os.Getenv("SEED_IMAGE_CATALOG"); path != "" {
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(SeedJSON(), want) {
			t.Fatalf("the embedded seed is not %s", path)
		}
		m, err := Seed()
		if err != nil {
			t.Fatal(err)
		}
		if m.IsUnstamped() || strings.HasPrefix(m.CatalogVersion, "dev.") || m.SHA256 == "" {
			t.Fatalf("a script build embeds an unstamped seed: %q", m.CatalogVersion)
		}
		return
	}
	checkedIn, err := os.ReadFile("catalog-seed.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(SeedJSON(), checkedIn) {
		t.Fatal("plain go test embeds something other than the checked-in seed")
	}
	m, err := Seed()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := manifest.Parse(checkedIn)
	if err != nil {
		t.Fatal(err)
	}
	want, err := manifest.DevelopmentCatalogVersion(raw)
	if err != nil {
		t.Fatal(err)
	}
	if m.CatalogVersion != want || !strings.HasPrefix(want, "dev.") {
		t.Fatalf("unstamped seed is named %q, want %q", m.CatalogVersion, want)
	}
}
