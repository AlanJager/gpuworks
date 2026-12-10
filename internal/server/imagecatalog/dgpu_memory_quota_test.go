package imagecatalog

import (
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/manifest"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestCatalogOwnsDGPUMemoryQuotaDeclaration(t *testing.T) {
	st, err := store.Open("file:imagecatalog_dgpu_memory_quota?mode=memory&cache=shared", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const image = "gpuworks/gpuworks-runner:cann9.2-910b-vllm0.32.0rc1-r1"
	const mirror = "quay.io/" + image
	catalog, err := Seed()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ImportManifest(st, SeedJSON()); err != nil {
		t.Fatal(err)
	}
	check := func(ref string, want *bool) {
		t.Helper()
		row, err := st.ResolveImageRef(ref)
		if err != nil {
			t.Fatal(err)
		}
		if (row.DGPUSupported == nil) != (want == nil) || want != nil && *row.DGPUSupported != *want {
			t.Fatalf("quota declaration for %q: row=%+v, want %v", ref, row, want)
		}
	}
	check(image, new(false))
	check(mirror, new(false))
	check("swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-runner:hggc13.0-vllm0.34.0-r1", nil)

	importCapability := func(version string, dgpu *bool) {
		t.Helper()
		for _, series := range catalog.Series {
			for i := range series.Versions {
				if series.Versions[i].ImageRef == image {
					series.Versions[i].Capabilities.DGPU = dgpu
				}
			}
		}
		catalog.CatalogVersion = version
		catalog.SHA256 = manifest.ComputeSHA256(catalog)
		body, err := json.Marshal(catalog)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ImportManifest(st, body); err != nil {
			t.Fatal(err)
		}
		check(mirror, dgpu)
	}
	importCapability("test-supported", new(true))
	importCapability("test-cleared", nil)
}
