package deployment

import (
	"errors"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type priorityStoreFake struct {
	deps                     []store.Deployment
	reqs                     map[uint]nodelabel.Requirements
	listErr, reqsErr, offErr error
	turnedOff                []uint
}

func (f *priorityStoreFake) DeploymentsWithPrioritySchedulingOn() ([]store.Deployment, error) {
	return f.deps, f.listErr
}

func (f *priorityStoreFake) DeploymentRequirementsFor([]uint) (map[uint]nodelabel.Requirements, error) {
	return f.reqs, f.reqsErr
}

func (f *priorityStoreFake) TurnOffDeploymentPriorityScheduling(ids []uint) (int64, error) {
	if f.offErr != nil {
		return 0, f.offErr
	}
	f.turnedOff = append(f.turnedOff, ids...)
	return int64(len(ids)), nil
}

// Startup turns the switch off exactly where the launch leaves it out: an
// unverified vendor, a PD deployment, a manual command. A launch that runs
// with it keeps it.
func TestTurnOffUnrunPrioritySchedulingTurnsOffOnlyWhatTheLaunchLeavesOut(t *testing.T) {
	fake := &priorityStoreFake{
		deps: []store.Deployment{
			{ID: 1, Engine: "vllm", PriorityScheduling: true},
			{ID: 2, Engine: "vllm", PriorityScheduling: true},
			{ID: 3, Engine: "vllm", PriorityScheduling: true, Placement: `{"pd":{"mode":"sglang_mooncake","roles":{"prefill":{"units":[{"node_uuid":"n1"}]},"decode":{"units":[{"node_uuid":"n2"}]}}}}`},
			{ID: 4, Engine: "vllm", PriorityScheduling: true, ContainerOverrides: `{"command_mode":"manual","cmd_display":"sleep infinity"}`},
			{ID: 5, Engine: "vllm", PriorityScheduling: true},
		},
		reqs: map[uint]nodelabel.Requirements{
			1: {nodelabel.KeyVendor: {"nvidia"}},
			2: {nodelabel.KeyVendor: {"ascend"}},
		},
	}
	off, err := TurnOffUnrunPriorityScheduling(fake)
	if err != nil {
		t.Fatal(err)
	}
	if want := []uint{2, 3, 4}; off != 3 || !slices.Equal(fake.turnedOff, want) {
		t.Fatalf("turned off %d %v, want %v", off, fake.turnedOff, want)
	}
}

func TestTurnOffUnrunPrioritySchedulingStopsOnAnError(t *testing.T) {
	want := errors.New("injected")
	for _, tc := range []struct {
		name string
		fake *priorityStoreFake
	}{
		{"list", &priorityStoreFake{listErr: want}},
		{"requirements", &priorityStoreFake{deps: []store.Deployment{{ID: 1, Engine: "vllm", PriorityScheduling: true}}, reqsErr: want}},
		{"write", &priorityStoreFake{deps: []store.Deployment{{ID: 1, Engine: "vllm", PriorityScheduling: true}}, reqs: map[uint]nodelabel.Requirements{1: {nodelabel.KeyVendor: {"ascend"}}}, offErr: want}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := TurnOffUnrunPriorityScheduling(tc.fake); !errors.Is(err, want) {
				t.Fatalf("err = %v, want the injected one", err)
			}
		})
	}
	// A row whose launch cannot be read aborts with its id, rather than
	// being guessed off or on.
	broken := &priorityStoreFake{deps: []store.Deployment{{ID: 7, Engine: "vllm", PriorityScheduling: true, ExtraArgs: `--a "unterminated`}}}
	if _, err := TurnOffUnrunPriorityScheduling(broken); err == nil || len(broken.turnedOff) != 0 {
		t.Fatalf("unreadable launch: err=%v turned off %v", err, broken.turnedOff)
	}
	// Nothing stored on: nothing is read or written.
	if off, err := TurnOffUnrunPriorityScheduling(&priorityStoreFake{reqsErr: want}); err != nil || off != 0 {
		t.Fatalf("empty: off=%d err=%v", off, err)
	}
}
