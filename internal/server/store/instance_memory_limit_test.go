package store

import (
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

// The memory limit an instance was launched with is read from its launch
// snapshot, for the instance itself and for the instances a list of
// events names; an instance launched without one reads as none.
func TestInstanceMemoryLimitIsTheLaunchSnapshots(t *testing.T) {
	s := newTestStore(t)
	launch := func(uuid string, resources *proto.ContainerResources) *Instance {
		t.Helper()
		spec, err := json.Marshal(proto.InstanceDesiredState{ResolvedLaunch: proto.ResolvedLaunch{Resources: resources}})
		if err != nil {
			t.Fatal(err)
		}
		in, err := s.CreateInstance(&Instance{UUID: uuid, DeploymentID: 1, State: proto.InstFailed, DesiredStateJSON: string(spec)})
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	limited := launch("limited", &proto.ContainerResources{MemoryBytes: 8 << 30, MemorySource: proto.ContainerResourceSourceDeployment})
	cpuOnly := launch("cpu-only", &proto.ContainerResources{CPUMillis: 4000, CPUSource: proto.ContainerResourceSourceTemplate})
	unlimited := launch("unlimited", nil)
	if got := limited.MemoryLimit(); got != 8<<30 {
		t.Fatalf("limited.MemoryLimit() = %d", got)
	}
	if got := cpuOnly.MemoryLimit() + unlimited.MemoryLimit() + (&Instance{DesiredStateJSON: "{"}).MemoryLimit(); got != 0 {
		t.Fatalf("instances without a memory limit read %d", got)
	}
	got, err := s.InstanceMemoryLimits([]string{"limited", "cpu-only", "unlimited", "gone"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["limited"] != 8<<30 {
		t.Fatalf("InstanceMemoryLimits = %v", got)
	}
	if got, err := s.InstanceMemoryLimits(nil); err != nil || len(got) != 0 {
		t.Fatalf("no uuids: %v %v", got, err)
	}
}
