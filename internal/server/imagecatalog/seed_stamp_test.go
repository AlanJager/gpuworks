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
	seed, err := Seed()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkEmbeddedSeed(SeedJSON(), checkedIn, seed.CatalogVersion, build); err != nil {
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
// reported is the catalog version Seed gives the embedded seed: its own when
// it is stamped, its development version when it is not. A server records
// that version, and "check for updates" offers a development build the
// channel's catalog because the two never match.
func checkEmbeddedSeed(embedded, checkedIn []byte, reported string, build seedBuild) error {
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
	if build.scriptSeed != "" && (build.history || build.publishedAt != "") && (m.IsUnstamped() || m.SHA256 == "") {
		return fmt.Errorf("a script build with a date to stamp with embeds an unstamped seed: %q", m.CatalogVersion)
	}
	if !m.IsUnstamped() {
		if reported != m.CatalogVersion {
			return fmt.Errorf("the stamped seed is reported by Seed as %q, not as its own version %q", reported, m.CatalogVersion)
		}
		return nil
	}
	if !bytes.Equal(embedded, checkedIn) {
		return errors.New("an unstamped embedded seed differs from the checked-in one")
	}
	dev, err := manifest.DevelopmentCatalogVersion(m)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(dev, "dev.") {
		return fmt.Errorf("the development version of the unstamped seed is %q, which does not start with %q", dev, "dev.")
	}
	if reported != dev {
		return fmt.Errorf("the unstamped seed is reported by Seed as %q, want its development version %q", reported, dev)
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
	unstampedManifest, err := manifest.Parse(checkedIn)
	if err != nil {
		t.Fatal(err)
	}
	dev, err := manifest.DevelopmentCatalogVersion(unstampedManifest)
	if err != nil {
		t.Fatal(err)
	}
	stampedManifest, err := manifest.Parse(stamped)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		embedded []byte
		reported string // what Seed reports; empty is what it should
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
		{name: "Seed reports the unstamped seed as unstamped", embedded: checkedIn, reported: manifest.UnstampedCatalogVersion, build: seedBuild{history: true}, fails: "the unstamped seed is reported by Seed"},
		{name: "Seed reports a source archive's seed as unstamped", embedded: checkedIn, reported: manifest.UnstampedCatalogVersion, build: seedBuild{scriptSeed: unstampedFile}, fails: "the unstamped seed is reported by Seed"},
		{name: "Seed renames a stamped seed", embedded: stamped, reported: dev, build: seedBuild{scriptSeed: stampedFile, history: true}, fails: "the stamped seed is reported by Seed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reported := tc.reported
			if reported == "" {
				reported = dev
				if bytes.Equal(tc.embedded, stamped) {
					reported = stampedManifest.CatalogVersion
				}
			}
			err := checkEmbeddedSeed(tc.embedded, checkedIn, reported, tc.build)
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
