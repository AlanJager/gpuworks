package planning

import (
	"fmt"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// CardCountOf asks the rule itself which counts it takes, on cards like the
// node's, and calls a refusal a count refusal only when the rule takes some
// count but not the one the request states.
func TestCardCountOfAsksTheRuleWhichCountsItTakes(t *testing.T) {
	node := &store.Node{GPUs: []store.GPU{
		{Index: 0, Name: "NVIDIA L40S", Vendor: "NVIDIA", MemoryTotal: 48 << 30},
		{Index: 1, Name: "NVIDIA L40S", Vendor: "NVIDIA", MemoryTotal: 48 << 30},
		{Index: 2, Name: "NVIDIA L40S", Vendor: "NVIDIA", MemoryTotal: 48 << 30},
		{Index: 3, Name: "NVIDIA L40S", Vendor: "NVIDIA", MemoryTotal: 48 << 30},
	}}
	rule := func(body string) string {
		return "def resolve(gpu):\n" + body + "    return accept(gpu_memory_mib_per_device=1024)\n"
	}
	exactlyEight := rule("    if gpu.count != 8: return reject(\"this recipe requires exactly 8 GPUs per node\")\n")
	rejected := &scheduler.Reason{Code: scheduler.ReasonPlacementRejected, Params: map[string]any{"detail": "refused"}}
	for _, test := range []struct {
		name     string
		in       Input
		refusal  *scheduler.Reason
		want     string
		wantNone bool
	}{
		{name: "stated tp the rule does not take, on a node with fewer cards than it does",
			in: Input{Node: node, PlacementResolver: exactlyEight, Parallel: parallelism.Spec{TP: 4}}, refusal: rejected, want: "placement.tp 4 [8] on node 4 []"},
		{name: "tp and pp give the count per node",
			in: Input{Node: node, PlacementResolver: rule("    if gpu.count != 4: return reject(\"four\")\n"), Parallel: parallelism.Spec{TP: 1, PP: 2}}, refusal: rejected, want: "placement.tp 2 [4] on node 4 [4]"},
		{name: "pinned cards state the count when no degree is stated",
			in: Input{Node: node, PlacementResolver: rule("    if gpu.count < 2: return reject(\"two or more\")\n"), GPUIndexes: []int{3}}, refusal: rejected, want: "placement.gpus 1 [2 3 4 5 6 7 8 9 10 11 12 13 14 15 16] on node 4 [2 3 4]"},
		// The rule is asked about cards like the one the request pins, not
		// the node's first: on the 80 GiB card it takes two.
		{name: "a mixed node is asked about the pinned card",
			in: Input{Node: &store.Node{GPUs: []store.GPU{
				{Index: 0, Name: "small", Vendor: "NVIDIA", MemoryTotal: 24 << 30},
				{Index: 1, Name: "large", Vendor: "NVIDIA", MemoryTotal: 80 << 30},
				{Index: 2, Name: "large", Vendor: "NVIDIA", MemoryTotal: 80 << 30},
			}}, PlacementResolver: rule("    if gpu.min_memory_gib < 80 or gpu.count != 2: return reject(\"two large\")\n"), GPUIndexes: []int{1}}, refusal: rejected, want: "placement.gpus 1 [2] on node 3 [2]"},
		{name: "the rule reads nnodes",
			in: Input{Node: node, PlacementResolver: rule("    if gpu.nnodes != 2 or gpu.count != 2: return reject(\"two by two\")\n"), Parallel: parallelism.Spec{TP: 2, NNodes: 2}}, refusal: rejected, want: "placement.tp 1 [2] on node 4 [2]"},
		{name: "a memory rule takes no count at all", wantNone: true,
			in: Input{Node: node, PlacementResolver: rule("    if gpu.min_memory_gib < 80: return reject(\"80 GiB\")\n"), Parallel: parallelism.Spec{TP: 2}}, refusal: rejected},
		{name: "the requested count is taken: the refusal is about something else", wantNone: true,
			in: Input{Node: node, PlacementResolver: rule("    if gpu.count != 2: return reject(\"two\")\n"), Parallel: parallelism.Spec{TP: 2}}, refusal: rejected},
		{name: "automatic: the scheduler chose the counts", wantNone: true,
			in: Input{Node: node, PlacementResolver: exactlyEight}, refusal: rejected},
		{name: "a refusal that is not the rule's", wantNone: true,
			in: Input{Node: node, PlacementResolver: exactlyEight, Parallel: parallelism.Spec{TP: 4}}, refusal: &scheduler.Reason{Code: scheduler.ReasonNoFit}},
		{name: "no rule", wantNone: true,
			in: Input{Node: node, Parallel: parallelism.Spec{TP: 4}}, refusal: rejected},
		{name: "a rule that fails", wantNone: true,
			in: Input{Node: node, PlacementResolver: rule("    if gpu.count != 8: return reject(\"\")\n"), Parallel: parallelism.Spec{TP: 4}}, refusal: rejected},
		{name: "a node without cards", wantNone: true,
			in: Input{Node: &store.Node{}, PlacementResolver: exactlyEight, Parallel: parallelism.Spec{TP: 4}}, refusal: rejected},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := CardCountOf(test.in, test.refusal)
			if test.wantNone {
				if got != nil {
					t.Fatalf("CardCountOf = %+v, want none", got)
				}
				return
			}
			if got == nil || fmt.Sprintf("%s %d %v on node %d %v", got.Field, got.Requested, got.Accepted, got.NodeGPUs, got.OnNode()) != test.want {
				t.Fatalf("CardCountOf = %+v, want %s", got, test.want)
			}
		})
	}
}

// The cards the rule is shown are the node's own as far as they go, then
// further indexes, all like the card asked about.
func TestCardsLikeExtendsTheNodesOwnCards(t *testing.T) {
	cards := []store.GPU{{Index: 2, Name: "A", Vendor: " NVIDIA ", MemoryTotal: 24 << 30}, {Index: 5, Name: "B", MemoryTotal: 80 << 30}}
	got := cardsLike(cards, cards[0], 4, true, 0)
	if fmt.Sprintf("%v %v %v %v %v %v %v %v", got.Count, got.Indexes, got.Names, got.MemoriesGiB, got.MinMemoryGiB, got.Vendor, got.Automatic, got.NNodes) != "4 [2 5 6 7] [A A A A] [24 24 24 24] 24 nvidia true 1" {
		t.Fatalf("cardsLike = %+v", got)
	}
}

func TestCardsLikeCopiesTheCardAskedAbout(t *testing.T) {
	cards := []store.GPU{{Index: 0, Name: "A", MemoryTotal: 24 << 30}, {Index: 1, Name: "B", MemoryTotal: 80 << 30}}
	got := cardsLike(cards, cards[1], 3, false, 2)
	if fmt.Sprintf("%v %v %v %v %v %v", got.Count, got.Indexes, got.Names, got.MemoriesGiB, got.Automatic, got.NNodes) != "3 [0 1 2] [B B B] [80 80 80] false 2" {
		t.Fatalf("cardsLike = %+v", got)
	}
}
