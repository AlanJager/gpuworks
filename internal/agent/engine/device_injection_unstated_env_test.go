package engine

import (
	"maps"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
)

// The off values of the vendor's device switches and platform-owned keys
// are written over an image's own where the launch does not state the key;
// a key the launch states keeps its value, an empty one included (ADR 0129
// decision 8). The workload's own map is not edited.
func TestApplyRuntimeInjectionWritesOffValuesTheLaunchDoesNotState(t *testing.T) {
	own := map[string]string{"NVIDIA_MOFED": "enabled", "NVIDIA_IMEX_CHANNELS": "", "HF_HOME": "/cache"}
	before := maps.Clone(own)
	ws := runtime.WorkloadSpec{Env: own}
	inj := gpu.RuntimeInjection{
		Env:         map[string]string{"CUDA_VISIBLE_DEVICES": "1"},
		Grant:       runtime.DeviceGrant{ToolkitDevices: []int{1}},
		UnstatedEnv: map[string]string{"NVIDIA_MOFED": "disabled", "NVIDIA_GDS": "disabled", "NVIDIA_IMEX_CHANNELS": "void"},
	}
	applyRuntimeInjection(&ws, inj, []int{1}, runtime.TargetNamed("docker"))
	want := map[string]string{"NVIDIA_MOFED": "enabled", "NVIDIA_IMEX_CHANNELS": "", "NVIDIA_GDS": "disabled", "HF_HOME": "/cache", "CUDA_VISIBLE_DEVICES": "0"}
	if !maps.Equal(ws.Env, want) {
		t.Fatalf("env = %v, want %v", ws.Env, want)
	}
	if !maps.Equal(own, before) {
		t.Fatalf("the workload's own env was edited: %v", own)
	}
}
