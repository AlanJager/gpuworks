package nerdctl

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
)

// The run command passes the toolkit's selection variable as void beside
// the granted cards, over the workload's own value (ADR 0129 decision 8).
func TestBuildRunArgsVoidsTheToolkitSelection(t *testing.T) {
	args := New().buildRunArgs(runtime.WorkloadSpec{
		Name: "gpuworks-test", Image: "fake",
		Env:   map[string]string{"NVIDIA_VISIBLE_DEVICES": "all"},
		Grant: runtime.DeviceGrant{ToolkitDevices: []int{1}},
	})
	if !slices.Contains(args, "NVIDIA_VISIBLE_DEVICES=void") || slices.Contains(args, "NVIDIA_VISIBLE_DEVICES=all") {
		t.Fatalf("run args %v: want the selection variable void", args)
	}
	if i := slices.Index(args, "--gpus"); i < 0 || args[i+1] != `"device=1"` {
		t.Fatalf("run args %v: the granted card is not requested", args)
	}
}
