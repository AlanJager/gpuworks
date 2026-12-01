package deployment

import (
	"errors"
	"maps"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type priorityStoreFake struct {
	deps                     []store.Deployment
	reqs                     map[uint]nodelabel.Requirements
	listErr, reqsErr, offErr error
	turnedOff                map[uint]store.PriorityOffReason
}

func (f *priorityStoreFake) DeploymentsWithPrioritySchedulingOn() ([]store.Deployment, error) {
	return f.deps, f.listErr
}

func (f *priorityStoreFake) DeploymentRequirementsFor([]uint) (map[uint]nodelabel.Requirements, error) {
	return f.reqs, f.reqsErr
}

func (f *priorityStoreFake) TurnOffDeploymentPriorityScheduling(reasons map[uint]store.PriorityOffReason) (int64, error) {
	if f.offErr != nil {
		return 0, f.offErr
	}
	f.turnedOff = reasons
	return int64(len(reasons)), nil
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
	off, skipped, err := TurnOffUnrunPriorityScheduling(fake)
	if err != nil || len(skipped) != 0 {
		t.Fatalf("err=%v skipped=%v", err, skipped)
	}
	// Each row is turned off with the reason its launch leaves the switch
	// out, which its timeline event carries.
	want := map[uint]string{2: messages.ErrorPrioritySchedulingTargetUnverified, 3: messages.ErrorPrioritySchedulingPDUnsupported, 4: messages.ErrorPrioritySchedulingLaunchUnsupported}
	if off != 3 || !maps.Equal(reasonCodes(fake.turnedOff), want) {
		t.Fatalf("turned off %d %v, want %v", off, fake.turnedOff, want)
	}
	// The refusal's params travel with its code, for the timeline's text.
	if fake.turnedOff[2].Params["vendor"] == nil {
		t.Fatalf("the unverified vendor's reason lost its params: %+v", fake.turnedOff[2])
	}
}

func reasonCodes(reasons map[uint]store.PriorityOffReason) map[uint]string {
	out := map[uint]string{}
	for id, reason := range reasons {
		out[id] = reason.Code
	}
	return out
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
			if _, _, err := TurnOffUnrunPriorityScheduling(tc.fake); !errors.Is(err, want) {
				t.Fatalf("err = %v, want the injected one", err)
			}
		})
	}
	// A row whose launch cannot be read is left as stored and reported, not
	// guessed off or on; the rows after it are still judged, and the server
	// still starts.
	broken := &priorityStoreFake{
		deps: []store.Deployment{
			{ID: 7, Engine: "vllm", PriorityScheduling: true, ExtraArgs: `--a "unterminated`},
			{ID: 8, Engine: "vllm", PriorityScheduling: true, Placement: `{"pd":`},
			{ID: 9, Engine: "vllm", PriorityScheduling: true},
		},
		reqs: map[uint]nodelabel.Requirements{9: {nodelabel.KeyVendor: {"ascend"}}},
	}
	off, skipped, err := TurnOffUnrunPriorityScheduling(broken)
	if err != nil || off != 1 || !maps.Equal(reasonCodes(broken.turnedOff), map[uint]string{9: messages.ErrorPrioritySchedulingTargetUnverified}) {
		t.Fatalf("unreadable rows: off=%d turned off %v err=%v", off, broken.turnedOff, err)
	}
	if len(skipped) != 2 || skipped[7] == nil || skipped[8] == nil {
		t.Fatalf("skipped = %v, want rows 7 and 8 with their errors", skipped)
	}
	// Nothing stored on: nothing is read or written.
	if off, _, err := TurnOffUnrunPriorityScheduling(&priorityStoreFake{reqsErr: want}); err != nil || off != 0 {
		t.Fatalf("empty: off=%d err=%v", off, err)
	}
}
