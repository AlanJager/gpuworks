package deploy

import (
	"errors"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The launch carries its resolved limits, with where each came from, for the
// cards placement assigned it; a launch no layer limits carries none, so its
// wire form is what it was before limits existed.
func TestResolveLaunchCarriesTheContainerLimits(t *testing.T) {
	params := Params{ModelPath: "/model", APIPort: 30000, AssignedGPUs: 2, TensorParallel: 2}
	resolve := func(layers ResourceLayers) ResolvedLaunch {
		t.Helper()
		launch, err := ResolveLaunch(ResolveLaunchInput{Engine: vLLMEngine{}, Params: params, Resources: layers})
		if err != nil {
			t.Fatal(err)
		}
		return launch
	}
	if got := resolve(ResourceLayers{}); got.Resources != nil {
		t.Fatalf("no layer states a limit, launch has %+v", got.Resources)
	}
	got := resolve(ResourceLayers{
		Deployment: ResourceLayer{CPUMillis: 6000},
		Template:   ResourceLayer{CPUMillis: 3000, MemoryBytes: 96 << 30},
		Site:       SiteResourceDefault{CPUPerCardMillis: 4000, MemoryPerCardBytes: 32 << 30},
	})
	want := proto.ContainerResources{CPUMillis: 6000, MemoryBytes: 96 << 30, CPUSource: proto.ContainerResourceSourceDeployment, MemorySource: proto.ContainerResourceSourceTemplate}
	if got.Resources == nil || *got.Resources != want {
		t.Fatalf("resources = %+v, want %+v", got.Resources, want)
	}
	site := resolve(ResourceLayers{Site: SiteResourceDefault{MemoryPerCardBytes: 32 << 30}})
	if site.Resources == nil || site.Resources.MemoryBytes != 64<<30 || site.Resources.MemorySource != proto.ContainerResourceSourceSiteDefault || site.Resources.CPUMillis != 0 {
		t.Fatalf("site default for two cards = %+v, want 64 GiB", site.Resources)
	}
	// The docker args carry no limit option: the driver writes the typed
	// field (ADR 0121 decision 6).
	for _, arg := range got.DockerArgs {
		if dockerOptionName(arg) == "--cpus" || dockerOptionName(arg) == "--memory" {
			t.Fatalf("docker args restate the limit: %v", got.DockerArgs)
		}
	}
}

// A memory limit below what the engine writes in full - the CPU KV tier it
// runs with and its CPU weight offload - is refused, naming both; a limit a
// layer states wrongly is refused naming the resource.
func TestResolveLaunchChecksTheLimitsAgainstTheLaunch(t *testing.T) {
	params := Params{ModelPath: "/model", APIPort: 30000, AssignedGPUs: 1, TensorParallel: 1,
		Quick: LaunchConfig{KVOffloadingSize: 40, CPUOffloadGB: 8}}
	_, err := ResolveLaunch(ResolveLaunchInput{Engine: vLLMEngine{}, Params: params,
		Resources: ResourceLayers{Deployment: ResourceLayer{MemoryBytes: 32 << 30}}})
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != messages.ErrorContainerMemoryLimitBelowLaunchNeed ||
		product.Params()["tier_gib"] != float64(40) || product.Params()["offload_gib"] != float64(8) {
		t.Fatalf("err = %v, want %s with the tier and the offload", err, messages.ErrorContainerMemoryLimitBelowLaunchNeed)
	}
	launch, warnings, err := ResolveLaunchWithWarnings(ResolveLaunchInput{Engine: vLLMEngine{}, Params: params,
		Resources: ResourceLayers{Deployment: ResourceLayer{MemoryBytes: 48 << 30, CPUMillis: 500}}})
	if err != nil || launch.Resources == nil || launch.Resources.MemoryBytes != 48<<30 {
		t.Fatalf("a limit over the floor: %+v err=%v", launch.Resources, err)
	}
	var codes []string
	for _, w := range warnings {
		codes = append(codes, w.Code)
	}
	if !slices.Contains(codes, messages.WarningContainerCPULimitBelowEngineNeed) {
		t.Fatalf("warnings = %v, want %s for half a core", codes, messages.WarningContainerCPULimitBelowEngineNeed)
	}
	_, err = ResolveLaunch(ResolveLaunchInput{Engine: vLLMEngine{}, Params: params,
		Resources: ResourceLayers{Template: ResourceLayer{CPUMillis: -3}}})
	if !errors.As(err, &product) || product.Code() != messages.ErrorContainerLimitInvalid || product.Params()["resource"] != ResourceCPU {
		t.Fatalf("err = %v, want %s naming cpu", err, messages.ErrorContainerLimitInvalid)
	}
}
