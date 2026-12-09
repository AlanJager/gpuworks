package imagecatalog

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/manifest"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// TestEmbeddedSeedIsTheStampedOneWhenBuiltThroughTheScript checks the seed
// this test binary embeds, however it was built (see checkEmbeddedSeed).
func TestEmbeddedSeedIsTheStampedOneWhenBuiltThroughTheScript(t *testing.T) {
	checkedIn, err := os.ReadFile("catalog-seed.json")
	if err != nil {
		t.Fatal(err)
	}
	_, statErr := os.Stat(filepath.Join("..", "..", "..", ".git"))
	build := seedBuild{
		scriptSeed:  os.Getenv("SEED_IMAGE_CATALOG"),
		history:     statErr == nil,
		publishedAt: os.Getenv("SEED_IMAGE_CATALOG_PUBLISHED_AT"),
	}
	if err := checkEmbeddedSeed(SeedJSON(), checkedIn, build); err != nil {
		t.Fatal(err)
	}
	if _, err := Seed(); err != nil {
		t.Fatal(err)
	}
}

// seedBuild is what a test binary knows about how it was built.
type seedBuild struct {
	// scriptSeed is $SEED_IMAGE_CATALOG: scripts/seed_catalog.sh exports
	// the file it embedded; empty for plain go test.
	scriptSeed string
	// history: the module root is a Git checkout, so the script stamps the
	// seed for its last change (or stops when it cannot read that change).
	history bool
	// publishedAt is $SEED_IMAGE_CATALOG_PUBLISHED_AT, which the script
	// stamps with when it is set, history or not.
	publishedAt string
}

// checkEmbeddedSeed holds the embedded seed against how it was built:
//
//   - through scripts/seed_catalog.sh it is the file the script exported,
//     byte for byte, the same file release binaries and gpuworks-dist embed;
//     stamped whenever the script had a date to stamp with, and in a source
//     archive without Git history the checked-in seed, unstamped;
//   - with plain go test it is the checked-in, unstamped seed.
//
// An unstamped embedded seed is named with its development version.
func checkEmbeddedSeed(embedded, checkedIn []byte, build seedBuild) error {
	want, source := checkedIn, "the checked-in seed"
	if build.scriptSeed != "" {
		file, err := os.ReadFile(build.scriptSeed)
		if err != nil {
			return err
		}
		want, source = file, build.scriptSeed
	}
	if !bytes.Equal(embedded, want) {
		return fmt.Errorf("the embedded seed is not %s", source)
	}
	m, err := manifest.Parse(embedded)
	if err != nil {
		return err
	}
	if build.scriptSeed != "" && (build.history || build.publishedAt != "") {
		if m.IsUnstamped() || m.SHA256 == "" {
			return fmt.Errorf("a script build with a date to stamp with embeds an unstamped seed: %q", m.CatalogVersion)
		}
		return nil
	}
	if !m.IsUnstamped() {
		// A source archive build given a stamped catalog by hand.
		return nil
	}
	if !bytes.Equal(embedded, checkedIn) {
		return errors.New("an unstamped embedded seed differs from the checked-in one")
	}
	named, err := named(m)
	if err != nil {
		return err
	}
	dev, err := manifest.DevelopmentCatalogVersion(m)
	if err != nil {
		return err
	}
	if named.CatalogVersion != dev || !strings.HasPrefix(dev, "dev.") {
		return fmt.Errorf("unstamped seed is named %q, want %q", named.CatalogVersion, dev)
	}
	return nil
}

func TestCheckEmbeddedSeedForEachKindOfBuild(t *testing.T) {
	checkedIn, err := os.ReadFile("catalog-seed.json")
	if err != nil {
		t.Fatal(err)
	}
	stamped, err := manifest.Stamp(checkedIn, "2026-12-07")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	file := func(name string, body []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	stampedFile, unstampedFile := file("stamped.json", stamped), file("unstamped.json", checkedIn)
	cases := []struct {
		name     string
		embedded []byte
		build    seedBuild
		fails    string
	}{
		{name: "plain go test", embedded: checkedIn, build: seedBuild{history: true}},
		{name: "script build from a checkout", embedded: stamped, build: seedBuild{scriptSeed: stampedFile, history: true}},
		{name: "script build from a checkout that forgot to stamp", embedded: checkedIn, build: seedBuild{scriptSeed: unstampedFile, history: true}, fails: "embeds an unstamped seed"},
		{name: "script build with an explicit date that forgot to stamp", embedded: checkedIn, build: seedBuild{scriptSeed: unstampedFile, publishedAt: "2026-12-07"}, fails: "embeds an unstamped seed"},
		{name: "script build in a source archive without history", embedded: checkedIn, build: seedBuild{scriptSeed: unstampedFile}},
		{name: "script build in a source archive with an explicit date", embedded: stamped, build: seedBuild{scriptSeed: stampedFile, publishedAt: "2026-12-07"}},
		{name: "script build that embedded something else", embedded: checkedIn, build: seedBuild{scriptSeed: stampedFile, history: true}, fails: "the embedded seed is not"},
		{name: "plain go test that embedded something else", embedded: stamped, build: seedBuild{}, fails: "the embedded seed is not the checked-in seed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkEmbeddedSeed(tc.embedded, checkedIn, tc.build)
			switch {
			case tc.fails == "" && err != nil:
				t.Fatal(err)
			case tc.fails != "" && (err == nil || !strings.Contains(err.Error(), tc.fails)):
				t.Fatalf("got %v, want an error containing %q", err, tc.fails)
			}
		})
	}
}

// An upload of the checked-in, unstamped seed is named like a development
// build's embedded seed: it never records "unstamped" as the catalog version.
func TestImportingAnUnstampedCatalogRecordsItsDevelopmentVersion(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "catalog_unstamped"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	checkedIn, err := os.ReadFile("catalog-seed.json")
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
	result, err := ImportManifest(st, checkedIn)
	if err != nil {
		t.Fatal(err)
	}
	if result.CatalogVersion != want {
		t.Fatalf("imported version %q, want %q", result.CatalogVersion, want)
	}
	stamped, err := manifest.Stamp(checkedIn, "2026-12-07")
	if err != nil {
		t.Fatal(err)
	}
	if result, err := ImportManifest(st, stamped); err != nil || !strings.HasPrefix(result.CatalogVersion, "2026-12-07.") {
		t.Fatalf("stamped import: %q, %v", result.CatalogVersion, err)
	}
}
