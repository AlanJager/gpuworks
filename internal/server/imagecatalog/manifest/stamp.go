package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// UnstampedCatalogVersion is the catalog_version of the checked-in system
// catalog seed. The seed carries no date and no sha256 in the repository, so
// two changes to the runner matrix do not both rewrite its header; a release
// build stamps both in (Stamp, through scripts/seed_catalog.sh) before it
// compiles, and every binary and the published catalog carry the stamped file
// (ADR 0040, amendment 2026-12-09).
const UnstampedCatalogVersion = "unstamped"

// IsUnstamped reports whether m is the checked-in seed as the generator writes
// it, before a release build stamped it.
func (m Manifest) IsUnstamped() bool { return m.CatalogVersion == UnstampedCatalogVersion }

// SeriesDigest is the hex SHA-256 of the catalog's series alone, the part of
// a stamped catalog_version that names its content.
func SeriesDigest(m Manifest) (string, error) {
	series, err := json.Marshal(m.Series)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(series)
	return hex.EncodeToString(sum[:]), nil
}

// DevelopmentCatalogVersion names an unstamped catalog a binary was built
// with outside scripts/seed_catalog.sh: "dev." and the first eight hex digits
// of the series digest. It never has the shape of a published version, so it
// is never taken for one, and its projections are marked as custom ones.
func DevelopmentCatalogVersion(m Manifest) (string, error) {
	digest, err := SeriesDigest(m)
	if err != nil {
		return "", err
	}
	return "dev." + digest[:8], nil
}

// StampDate reads the date a catalog is stamped with: an ISO date, or an RFC
// 3339 timestamp (a commit's author date) taken in UTC.
func StampDate(value string) (string, error) {
	value = strings.TrimSpace(value)
	if _, err := time.Parse("2006-01-02", value); err == nil {
		return value, nil
	}
	if at, err := time.Parse(time.RFC3339, value); err == nil {
		return at.UTC().Format("2006-01-02"), nil
	}
	// The catalog version is <date>.<hash>: publication reads the date back
	// by cutting at the first dot, and only that shape gets the -schemaN
	// marker on its compatibility projections.
	return "", fmt.Errorf("catalog date %q must be YYYY-MM-DD or an RFC 3339 time", value)
}

// Stamp gives a generated catalog its published header: catalog_version
// <date>.<first eight hex digits of the series digest>, then sha256. The body
// is otherwise unchanged, so stamping the unstamped seed for the date it was
// last changed reproduces what the generator used to write. Stamping a
// stamped catalog again for the same date returns it unchanged.
func Stamp(body []byte, date string) ([]byte, error) {
	day, err := StampDate(date)
	if err != nil {
		return nil, err
	}
	m, err := Parse(body)
	if err != nil {
		return nil, err
	}
	if m.Signature != "" {
		return nil, errors.New("a signed catalog cannot be stamped again")
	}
	digest, err := SeriesDigest(m)
	if err != nil {
		return nil, err
	}
	m.CatalogVersion = day + "." + digest[:8]
	m.SHA256 = ComputeSHA256(m)
	return Encode(m)
}

// Encode writes a catalog the way the generator and Stamp do: two-space
// indented JSON and a final newline.
func Encode(m Manifest) ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}
