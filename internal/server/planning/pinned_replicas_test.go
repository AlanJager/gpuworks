package planning

import (
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Replicas of a deployment pinned to whole cards share those cards: each
// takes its TP×PP of them (its pipeline stages when TP is the scheduler's),
// so the cards hold len/per replicas at once. Cards the operator did not pick,
// memory-limited replicas and PD placements bound nothing.
func TestPinnedReplicaShortfallOf(t *testing.T) {
	pinned := func(doc string) Placement {
		p, err := ParsePlacement(doc)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, tc := range []struct {
		name      string
		placement Placement
		limited   bool
		replicas  int
		want      *PinnedReplicaShortfall
	}{
		{"one card, two replicas", pinned(`{"gpus":[0],"tp":1}`), false, 2, &PinnedReplicaShortfall{GPUs: []int{0}, PerReplica: 1, Replicas: 2, Room: 1}},
		{"one card, one replica", pinned(`{"gpus":[0],"tp":1}`), false, 1, nil},
		{"four cards, tp 2, three replicas", pinned(`{"gpus":[3,1,2,0],"tp":2}`), false, 3, &PinnedReplicaShortfall{GPUs: []int{0, 1, 2, 3}, PerReplica: 2, Replicas: 3, Room: 2}},
		{"four cards, tp 2, two replicas", pinned(`{"gpus":[0,1,2,3],"tp":2}`), false, 2, nil},
		{"tp left to the scheduler", pinned(`{"gpus":[0,1]}`), false, 3, &PinnedReplicaShortfall{GPUs: []int{0, 1}, PerReplica: 1, Replicas: 3, Room: 2}},
		{"a card named twice counts once", pinned(`{"gpus":[0,0],"tp":1}`), false, 2, &PinnedReplicaShortfall{GPUs: []int{0}, PerReplica: 1, Replicas: 2, Room: 1}},
		{"memory-limited replicas share", pinned(`{"gpus":[0],"tp":1}`), true, 4, nil},
		{"the plan's echoed cards are not a pin", pinned(`{"gpu_indexes":[0],"tp":1}`), false, 2, nil},
		{"an automatic request's cards are not a pin", pinned(`{"gpus":[0],"tp":1}`).WithoutOperatorChoice(), false, 2, nil},
		{"no cards", pinned(`{"tp":1}`), false, 8, nil},
	} {
		if got := PinnedReplicaShortfallOf(tc.placement, tc.limited, tc.replicas); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: shortfall = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// A stored deployment is judged on its one named node only, and the
// shortfall reads the same as a product error and as a scheduler reason.
func TestDeploymentPinnedReplicaShortfallStatesItsFigures(t *testing.T) {
	dep := &store.Deployment{Placement: `{"gpus":[0],"tp":1}`, Replicas: 2}
	if DeploymentPinnedReplicaShortfall(dep, nil, 2) != nil || DeploymentPinnedReplicaShortfall(dep, []string{"a", "b"}, 2) != nil {
		t.Fatal("a deployment that names no node, or several, was judged")
	}
	if DeploymentPinnedReplicaShortfall(&store.Deployment{Placement: dep.Placement, NNodes: 2}, []string{"a"}, 2) != nil {
		t.Fatal("a multi-node deployment was judged")
	}
	short := DeploymentPinnedReplicaShortfall(dep, []string{"a"}, 2)
	if short == nil {
		t.Fatal("no shortfall")
	}
	params := map[string]any{"gpus": []int{0}, "per_replica": 1, "replicas": 2, "maximum": 1}
	if err := short.Error(); err.Code() != messages.ErrorPinnedGPUsTooFew || !reflect.DeepEqual(err.Params(), params) {
		t.Fatalf("error = %s %v", err.Code(), err.Params())
	}
	node := &store.Node{UUID: "node-a", Hostname: "gpu-a"}
	params["node"] = node.DisplayName()
	if reason := short.Reason(node); !reflect.DeepEqual(reason, scheduler.Reason{Code: scheduler.ReasonPinnedGPUsTooFew, Params: params}) {
		t.Fatalf("reason = %+v", reason)
	}
}

// A refused preview of a replica pinned to more cards than its stated TP
// launches with its own TP, not with every pinned card: otherwise the
// engine's topology check fails first and its mismatch error stands in for
// the scheduler's refusal. Unstated, it takes every pinned card; pinned to
// fewer than its degree, the pinned count stands, so the mismatch is the
// error.
func TestARefusedPreviewOfAPinnedReplicaKeepsItsStatedCount(t *testing.T) {
	for _, tc := range []struct {
		doc  string
		want int
	}{
		{`{"gpus":[0,1],"tp":1}`, 1},
		{`{"gpus":[0,1,2,3],"tp":2}`, 2},
		{`{"gpus":[0,1]}`, 2},
		{`{"gpus":[0],"tp":1,"pp":2}`, 1},
		{`{"tp":2}`, 2},
		{`{}`, 1},
	} {
		placement, err := ParsePlacement(tc.doc)
		if err != nil {
			t.Fatal(err)
		}
		gpus, assigned, _ := previewPlacement(LaunchRequest{Placement: placement}, Output{}, placement.Parallelism(1))
		if assigned != tc.want || !reflect.DeepEqual(gpus, placement.GPUIndexes) {
			t.Errorf("%s: preview = %v %d, want the pinned cards and %d", tc.doc, gpus, assigned, tc.want)
		}
	}
}

// On a node whose vendor shares the pinned card by memory (Apple: replicas
// without a memory limit are admitted by their share of it, several on one
// card), the cards' count bounds nothing and the shortfall is dropped; on a
// whole-card vendor, on a node not known, or when the shared card is not one
// of the pinned ones, it stands.
func TestPinnedReplicaShortfallOnANodeThatSharesItsCardByMemory(t *testing.T) {
	placement, err := ParsePlacement(`{"gpus":[0],"tp":1}`)
	if err != nil {
		t.Fatal(err)
	}
	short := PinnedReplicaShortfallOf(placement, false, 2)
	if short == nil {
		t.Fatal("no shortfall on the cards' count")
	}
	mac := &store.Node{GPUs: []store.GPU{{Index: 0, Name: "Apple M4 Max", Vendor: "apple", ArchID: "M4 Max", MemoryTotal: 96 << 30}}}
	nvidia := &store.Node{GPUs: []store.GPU{{Index: 0, Name: "NVIDIA A100-SXM4-80GB", Vendor: "nvidia", ArchID: "sm_80", ComputeCapability: "8.0"}}}
	if got := short.On(mac); got != nil {
		t.Fatalf("an Apple node that shares its card by memory was bounded: %+v", got)
	}
	if got := short.On(nvidia); got != short {
		t.Fatalf("a whole-card node lost its shortfall: %+v", got)
	}
	if got := short.On(nil); got != short {
		t.Fatalf("a node not known lost its shortfall: %+v", got)
	}
	other, err := ParsePlacement(`{"gpus":[1],"tp":1}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := PinnedReplicaShortfallOf(other, false, 2).On(mac); got == nil {
		t.Fatal("a shortfall on cards the node does not share was dropped")
	}
	var none *PinnedReplicaShortfall
	if none.On(mac) != nil {
		t.Fatal("no shortfall became one")
	}
}
