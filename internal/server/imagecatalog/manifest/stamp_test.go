package manifest

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func checkedInSeed(t *testing.T) []byte {
	t.Helper()
	body, err := os.ReadFile("../catalog-seed.json")
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// The checked-in seed carries no date and no sha256, so changes to the runner
// matrix never collide in its header. `make image-manifest` writes it this
// way; a stamped seed committed by hand fails here.
func TestCheckedInSeedIsUnstamped(t *testing.T) {
	body := checkedInSeed(t)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["catalog_version"]) != `"`+UnstampedCatalogVersion+`"` {
		t.Fatalf("catalog_version = %s; the seed is stamped only at build time (run make image-manifest)", raw["catalog_version"])
	}
	if _, ok := raw["sha256"]; ok {
		t.Fatal("the checked-in seed carries a sha256; it is stamped only at build time (run make image-manifest)")
	}
	m, err := Parse(body)
	if err != nil || !m.IsUnstamped() {
		t.Fatalf("checked-in seed: unstamped=%v, %v", m.IsUnstamped(), err)
	}
}

func TestStampWritesThePublishedHeader(t *testing.T) {
	body := checkedInSeed(t)
	stamped, err := Stamp(body, "2026-12-07")
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(stamped)
	if err != nil {
		t.Fatalf("stamped seed does not validate: %v", err)
	}
	digest, err := SeriesDigest(m)
	if err != nil {
		t.Fatal(err)
	}
	if m.CatalogVersion != "2026-12-07."+digest[:8] || !publishedCatalogVersion.MatchString(m.CatalogVersion) {
		t.Fatalf("catalog_version = %q", m.CatalogVersion)
	}
	if m.SHA256 == "" || m.SHA256 != ComputeSHA256(m) {
		t.Fatalf("sha256 = %q, want %q", m.SHA256, ComputeSHA256(m))
	}
	// Only the header changes: the series are the checked-in ones, byte for byte.
	unstamped, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(unstamped.Series)
	got, _ := json.Marshal(m.Series)
	if !bytes.Equal(got, want) {
		t.Fatal("stamping changed the series")
	}
	again, err := Stamp(stamped, "2026-12-07")
	if err != nil || !bytes.Equal(again, stamped) {
		t.Fatalf("stamping a stamped seed for the same date changed it (err %v)", err)
	}
	// A commit's author time is taken in UTC.
	late, err := Stamp(body, "2026-12-07T23:30:00-03:00")
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := Parse(late); !strings.HasPrefix(m.CatalogVersion, "2026-12-08.") {
		t.Fatalf("RFC 3339 date stamped as %q", m.CatalogVersion)
	}
}

func TestStampRefuses(t *testing.T) {
	body := checkedInSeed(t)
	for _, date := range []string{"", "2026.12.07", "2026-13-01", "26-12-07"} {
		if _, err := Stamp(body, date); err == nil || !strings.Contains(err.Error(), "must be YYYY-MM-DD") {
			t.Errorf("date %q: %v", date, err)
		}
	}
	if _, err := Stamp([]byte(`{"schema_version":6}`), "2026-12-07"); err == nil {
		t.Error("stamped a catalog that does not validate")
	}
	stamped, err := Stamp(body, "2026-12-07")
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Replace(stamped, []byte(`"sha256": "`), []byte(`"sha256": "0`), 1)
	if _, err := Stamp(tampered, "2026-12-07"); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Errorf("stamped over a sha256 mismatch: %v", err)
	}
	m, _ := Parse(stamped)
	m.Signature = "signed"
	m.SHA256 = ComputeSHA256(m)
	signed, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Stamp(signed, "2026-12-07"); err == nil || !strings.Contains(err.Error(), "signed") {
		t.Errorf("stamped a signed catalog: %v", err)
	}
}

// A binary built without scripts/seed_catalog.sh names its seed "dev.<hash>":
// never a published version, and its projections are marked as custom ones.
func TestDevelopmentCatalogVersionIsNeverAPublishedOne(t *testing.T) {
	m, err := Parse(checkedInSeed(t))
	if err != nil {
		t.Fatal(err)
	}
	version, err := DevelopmentCatalogVersion(m)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := SeriesDigest(m)
	if version != "dev."+digest[:8] || publishedCatalogVersion.MatchString(version) {
		t.Fatalf("development version = %q", version)
	}
	m.CatalogVersion = version
	if m.IsLegacyProjection() {
		t.Fatal("a development catalog is taken for a legacy projection")
	}
	body, err := Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range []func([]byte) ([]byte, error){KVOffloadCatalog, SelectionCatalog, LegacyCatalog} {
		out, err := project(body)
		if err != nil {
			t.Fatal(err)
		}
		projected, err := Parse(out)
		if err != nil || !projected.IsLegacyProjection() || strings.HasPrefix(projected.CatalogVersion, "dev.") {
			t.Fatalf("projection %q: legacy=%v, %v", projected.CatalogVersion, projected.IsLegacyProjection(), err)
		}
	}
}
