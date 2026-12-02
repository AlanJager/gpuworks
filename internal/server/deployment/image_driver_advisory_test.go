package deployment

import (
	"context"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-608: a template pinned to a CUDA 13 runner evaluated on a 550-driver
// node said nothing, so the deployment pulled 9 GB before vLLM refused the
// driver. The node's driver fact reaches the template image's resolution.
func TestTemplateImageOnAnOldDriverCarriesTheDriverAdvisory(t *testing.T) {
	st, err := store.Open("file:deployment_image_driver_advisory_test?mode=memory&cache=shared", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const ref = "gpuworks/gpuworks-runner:cuda13.0-vllm0.30.0-r4"
	if _, err := st.UpsertImage(&store.Image{
		Engine: "vllm", EngineVersion: "0.30.0", Framework: "cuda", FrameworkVersion: "13.0", Arch: "multi",
		ImageRef: ref, Source: "official", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	s := New(Deps{Store: st})
	selection := templateSelection{Spec: &store.InferenceSpecRow{Image: ref}}
	node := func(driver, cuda string) *store.Node {
		return &store.Node{UUID: "nvidia-" + driver, Arch: "amd64", Framework: "cuda", FrameworkVersion: cuda, GPUDriver: driver,
			GPUs: []store.GPU{{Name: "NVIDIA GeForce RTX 3090", Vendor: "nvidia", Index: 0}}}
	}

	old := s.rankImage("vllm", selection, ref, node("550.144.03", "12.4"))
	if old.Image != ref || old.Blocking || !hasWarningCode(old.Warnings, messages.WarningImageDriverCompatibility) {
		t.Fatalf("550 driver: %+v, want the template image with a driver advisory", old)
	}
	if current := s.rankImage("vllm", selection, ref, node("580.126.09", "13.0")); hasWarningCode(current.Warnings, messages.WarningImageDriverCompatibility) {
		t.Fatalf("580 driver: %+v, want no driver advisory", current)
	}
}

// The advisory reaches the evaluate response the form renders, and the
// preview stays deployable: ADR 0019 keeps the driver check a warning.
func TestEvaluateShowsTheDriverAdvisoryForATemplateImage(t *testing.T) {
	const ref = "gpuworks/gpuworks-runner:cuda13.0-vllm0.30.0-r4"
	for _, tc := range []struct {
		driver, cuda string
		want         bool
	}{{"550.144.03", "12.4", true}, {"580.126.09", "13.0", false}} {
		t.Run(tc.driver, func(t *testing.T) {
			st, err := store.Open("file:evaluate_driver_advisory_"+tc.driver+"?mode=memory&cache=shared", bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			if _, err := st.UpsertImage(&store.Image{
				Engine: "vllm", EngineVersion: "0.30.0", Framework: "cuda", FrameworkVersion: "13.0", Arch: "multi",
				ImageRef: ref, Source: "official", Enabled: true,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.RegisterNode("rtx-node", store.HashToken("rtx-node"), "rtx-node"); err != nil {
				t.Fatal(err)
			}
			status := proto.NodeStatus{Sys: proto.SysInfo{Hostname: "rtx-node", Arch: "amd64", GPUVendor: "nvidia", GPUDriver: tc.driver, NvidiaDriver: tc.driver, Framework: "cuda", FrameworkVersion: tc.cuda, RuntimeDriver: "docker"},
				GPUs: []proto.GPUInfo{{Index: 0, UUID: "GPU-h100-0", Name: "NVIDIA H100", Vendor: "nvidia", ArchID: "sm_90", ComputeCapability: "9.0", MemoryTotalBytes: 80 << 30, DriverVersion: tc.driver, Healthy: true}}}
			if err := st.UpdateNodeStatus("rtx-node", status); err != nil {
				t.Fatal(err)
			}
			catalog := deploymentFlatFixture()
			catalog.Specs[0].Engine, catalog.Specs[0].Image, catalog.Specs[0].Args, catalog.Specs[0].PreStartArgv = "vllm", ref, `["--max-model-len","4096"]`, ""
			if err := st.ReconcileInferenceCatalog([]store.InferenceModel{catalog}); err != nil {
				t.Fatal(err)
			}
			template, err := st.InferenceModelByModelID(catalog.ModelID)
			if err != nil {
				t.Fatal(err)
			}
			model, err := st.UpsertModel(&store.Model{Source: "modelscope", SourceID: "Acme/Deploy-FP8", Name: "deploy", WeightBytes: 4 << 30})
			if err != nil {
				t.Fatal(err)
			}
			s := New(Deps{Store: st, Online: func(string) bool { return true }})
			resp, err := s.Evaluate(context.Background(), dto.EvaluateRequest{DeployRequest: dto.DeployRequest{Name: "driver", ModelID: model.ID, TemplateID: template.ID,
				TemplateSpecSource: "upstream", TemplateSpecName: "fp8-balanced", NodeUUID: "rtx-node", Placement: &placement.Document{}, QuickParams: map[string]any{}}})
			if err != nil {
				t.Fatal(err)
			}
			if !resp.OK || len(resp.Errors) != 0 {
				t.Fatalf("evaluate ok=%t errors=%+v, want a deployable preview", resp.OK, resp.Errors)
			}
			if resp.Image != ref {
				t.Fatalf("evaluate image = %q, want the template image %q", resp.Image, ref)
			}
			if got := hasWarningCode(resp.Warnings, messages.WarningImageDriverCompatibility); got != tc.want {
				t.Fatalf("driver advisory = %v, want %v (ok=%t warnings=%+v errors=%+v)", got, tc.want, resp.OK, resp.Warnings, resp.Errors)
			}
		})
	}
}

func hasWarningCode(warnings []messages.Warning, code string) bool {
	for _, w := range warnings {
		if w.Code == code {
			return true
		}
	}
	return false
}
