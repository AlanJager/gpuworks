package deploy

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// ADR 0019: an explicitly chosen image, the template's own image included,
// keeps the driver advisory. A CUDA 13 runner on a 550 driver must say so in
// evaluate instead of passing silently and failing after the pull (GWKS-608).
func TestOverrideImageKeepsDriverAdvisory(t *testing.T) {
	const ref = "gpuworks/gpuworks-runner:cuda13.0-vllm0.30.0-r4"
	candidates := []ImageCandidate{{Engine: "vllm", Framework: "cuda", FrameworkVersion: "13.0", Arch: "multi", ImageRef: ref, Source: "official", Enabled: true}}
	for _, tc := range []struct {
		name, driver string
		trusted      bool
		wantWarning  bool
	}{
		{"template image on a 550 driver", "550.144.03", true, true},
		{"explicit catalog image on a 550 driver", "550.144.03", false, true},
		{"template image on a 580 driver", "580.126.09", true, false},
		{"explicit catalog image on a 580 driver", "580.126.09", false, false},
		// An unknown driver proves nothing; it stays silent for either choice.
		{"template image on an unknown driver", "", true, false},
		{"explicit catalog image on an unknown driver", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveImageCatalog(ImageTarget{Engine: "vllm", Vendor: "nvidia", PlatformArch: "amd64", PlatformOS: "linux", DriverVersion: tc.driver, Override: ref, TrustedOverride: tc.trusted}, candidates)
			if got.Image != ref || got.Blocking {
				t.Fatalf("resolution = %+v, want %s and advisory only", got, ref)
			}
			var warning *messages.Warning
			for i := range got.Warnings {
				if got.Warnings[i].Code == messages.WarningImageDriverCompatibility {
					warning = &got.Warnings[i]
				}
			}
			if (warning != nil) != tc.wantWarning {
				t.Fatalf("driver warning = %+v, want present=%v (warnings %+v)", warning, tc.wantWarning, got.Warnings)
			}
			if warning == nil {
				return
			}
			want := map[string]any{"framework": "cuda", "framework_version": "13.0", "level": "warning", "reason": "driver is older than the minimum CUDA driver"}
			for key, value := range want {
				if warning.Params[key] != value {
					t.Errorf("param %s = %v, want %v (params %+v)", key, warning.Params[key], value, warning.Params)
				}
			}
		})
	}
}

// A CUDA image chosen for an Ascend or Hygon node is already reported as
// incompatible; its HDK or DTK driver is not a CUDA driver, so comparing it
// against the CUDA floor would add a false "driver too old" advisory.
func TestCrossVendorOverrideHasNoDriverAdvisory(t *testing.T) {
	const ref = "gpuworks/gpuworks-runner:cuda13.0-vllm0.30.0-r4"
	candidates := []ImageCandidate{{Engine: "vllm", Framework: "cuda", FrameworkVersion: "13.0", Arch: "multi", ImageRef: ref, Source: "official", Enabled: true}}
	for _, tc := range []struct {
		name, vendor, framework, frameworkVersion, driver string
	}{
		{"ascend 910B3 node", "ascend", "cann", "8.1", "25.0.rc1"},
		{"hygon node", "hygon", "dtk", "25.04.2", "6.3.16"},
		// Vendor unreported, but the node's framework is known and is not CUDA.
		{"ascend framework only", "", "cann", "8.1", "25.0.rc1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveImageCatalog(ImageTarget{Engine: "vllm", Vendor: tc.vendor, Framework: tc.framework, FrameworkVersion: tc.frameworkVersion, PlatformArch: "arm64", PlatformOS: "linux", DriverVersion: tc.driver, Override: ref}, candidates)
			codes := map[string]bool{}
			for _, w := range got.Warnings {
				codes[w.Code] = true
			}
			if !codes[messages.WarningImageOverrideIncompatible] || codes[messages.WarningImageDriverCompatibility] {
				t.Fatalf("warnings = %+v, want IMAGE_OVERRIDE_INCOMPATIBLE without a driver advisory", got.Warnings)
			}
		})
	}
}
