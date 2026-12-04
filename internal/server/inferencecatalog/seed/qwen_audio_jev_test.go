package seed

import (
	"context"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

// The Qwen-Audio-Jev templates admit one NVIDIA Ampere-or-newer GPU with
// enough memory for the BF16 weights; the catalog-wide contract tests cover
// pins, images, API declarations and offline launch expansion.
func TestQwenAudioJevPlacementAndChipGate(t *testing.T) {
	cases := []struct {
		modelID         string
		minMemoryGiB    float64
		rejectMemoryGiB float64
		reserveMiB      int64
	}{
		{modelID: "funaudiollm/qwen-audio-3.1-jev-tiny", minMemoryGiB: 6, rejectMemoryGiB: 4, reserveMiB: 6144},
		{modelID: "funaudiollm/qwen-audio-3.1-jev", minMemoryGiB: 80, rejectMemoryGiB: 48, reserveMiB: 73728},
	}
	for _, tc := range cases {
		t.Run(tc.modelID, func(t *testing.T) {
			_, spec := catalogSpec(t, tc.modelID, "bf16-callable-nvidia")

			predicate := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, CC: spec.GPUs.CC, Name: spec.GPUs.Name}
			for _, gpu := range []struct {
				chipmatch.GPU
				want bool
			}{
				{chipmatch.GPU{Vendor: "nvidia", Name: "RTX 2080 Ti", CC: 7.5}, false},
				{chipmatch.GPU{Vendor: "nvidia", Name: "RTX 3090", CC: 8.6}, true},
				{chipmatch.GPU{Vendor: "nvidia", Name: "H20-3e", CC: 9.0}, true},
			} {
				if got := chipmatch.Evaluate(gpu.GPU, predicate).Matched; got != gpu.want {
					t.Errorf("%s (cc %.1f) matched = %v, want %v", gpu.Name, gpu.CC, got, gpu.want)
				}
			}

			if spec.Placement == nil {
				t.Fatal("placement resolver is required")
			}
			resolve := func(count int, memGiB float64) placement.Result {
				t.Helper()
				res, err := placement.Resolve(context.Background(), spec.Placement.Resolver, placement.GPU{
					Count: count, Vendor: "nvidia", MinMemoryGiB: memGiB,
				})
				if err != nil {
					t.Fatalf("placement.Resolve(%d x %g GiB): %v", count, memGiB, err)
				}
				return res
			}
			if res := resolve(1, tc.minMemoryGiB); res.Reason != "" || res.GPUMemoryMiBPerDevice != tc.reserveMiB {
				t.Errorf("1 x %g GiB = %+v, want admitted with %d MiB reserved", tc.minMemoryGiB, res, tc.reserveMiB)
			}
			if res := resolve(1, tc.rejectMemoryGiB); res.Reason == "" {
				t.Errorf("1 x %g GiB must be rejected, got %+v", tc.rejectMemoryGiB, res)
			}
			if res := resolve(2, tc.minMemoryGiB); res.Reason == "" {
				t.Errorf("2 GPUs must be rejected, got %+v", res)
			}
		})
	}
}
