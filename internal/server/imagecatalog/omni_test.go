package imagecatalog

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/manifest"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestCatalogSyncResolvesOmniBySelectedImage(t *testing.T) {
	dsn := memdb.DSN(t, "catalog_omni")
	open := func() *store.Store {
		t.Helper()
		st, err := store.Open(dsn, bus.New())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}
	st, other := open(), open()
	if _, err := SyncSeed(st); err != nil {
		t.Fatal(err)
	}
	const builtin = "gpuworks/gpuworks-runner:cuda13.0-vllm0.30.0-r4"
	if support := other.ImageOmniSupport(builtin); support == nil || *support {
		t.Fatal("missing plain image declaration from seed")
	}

	const ref = "example/runner:r5"
	digest := "sha256:" + strings.Repeat("a", 64)
	check := func(reader *store.Store, support *bool) {
		t.Helper()
		for _, selected := range []string{ref, "docker.io/" + ref, "mirror.example:5000/team/run:r5", "mirror.example:5000/team/run@" + digest, "mirror.example:5000/team/run:r5@" + digest} {
			v := reader.ImageOmniSupport(selected)
			if (v == nil) != (support == nil) || v != nil && *v != *support {
				t.Fatalf("%s: unexpected declaration", selected)
			}
		}
		if reader.ImageOmniSupport("private.example/team/run@"+digest) != nil || reader.ImageOmniSupport(builtin) != nil {
			t.Fatal("manifest lookup used an undeclared source or superseded seed")
		}
	}

	// Uploads may reuse an operator-chosen catalog_version. Each successful
	// import replaces the complete declaration, including one that drops it.
	for _, support := range []*bool{new(true), new(false), nil} {
		v := manifest.ManifestVersion{ImageRef: ref, RegistrySources: []string{"mirror.example:5000/team/run:r5"}, RegistryDigest: digest, VLLMOmni: support}
		m := manifest.Manifest{SchemaVersion: manifest.RunnerSchema, CatalogVersion: "custom/r5", Series: []manifest.ManifestSeries{{
			Name: "runner", Engine: "vllm", Purpose: "inference", Versions: []manifest.ManifestVersion{v},
		}}}
		body, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ImportManifest(st, body); err != nil {
			t.Fatal(err)
		}
		check(st, support)
		check(other, support)
		if _, err := ImportManifest(st, []byte("{")); !errors.Is(err, ErrManifestInvalid) {
			t.Fatalf("invalid catalog: %v", err)
		}
		check(other, support)
	}
	if _, err := other.ResolveImageRef("mirror.example:5000/team/run@" + digest); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("registry digest lookup leaked into general image resolution: %v", err)
	}
}
