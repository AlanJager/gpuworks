package planning

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestCheckPinnedParallelism(t *testing.T) {
	for _, tc := range []struct {
		name      string
		placement Placement
		nnodes    int
		dp        int
		refused   bool
		required  int
	}{
		{"nothing pinned", Placement{TP: 4}, 2, 1, false, 0},
		{"degree derived from the pins", Placement{GPUIndexes: []int{0, 1}}, 2, 1, false, 0},
		{"single node: degree uses every pin", Placement{GPUIndexes: []int{0, 1}, TP: 2}, 1, 1, false, 0},
		{"single node: pins hold two replicas", Placement{GPUIndexes: []int{0, 1}, TP: 1}, 1, 1, false, 0},
		{"single node: degree needs more than pinned", Placement{GPUIndexes: []int{0}, TP: 2}, 1, 1, true, 2},
		// The pins are a pool, not a reservation (user decision 2026-12-01):
		// a spare pinned card is allowed; how many replicas the pool holds
		// is GWKS-572's PinnedReplicaShortfallOf.
		{"single node: a spare pinned card", Placement{GPUIndexes: []int{0, 1, 2}, TP: 2}, 1, 1, false, 0},
		{"single node: degree needs more than two pins", Placement{GPUIndexes: []int{0, 1}, TP: 4}, 1, 1, true, 4},
		{"single node: dp counts", Placement{GPUIndexes: []int{0, 1}, TP: 1}, 1, 2, false, 0},
		{"single node: dp needs more", Placement{GPUIndexes: []int{0, 1}, TP: 2}, 1, 2, true, 4},
		{"two nodes: every pin used", Placement{GPUIndexes: []int{0, 1}, TP: 4}, 2, 1, false, 0},
		{"two nodes: tp and pp over every pin", Placement{GPUIndexes: []int{0, 1}, TP: 2, PP: 2}, 2, 1, false, 0},
		{"two nodes: pins left idle (GWKS-589)", Placement{GPUIndexes: []int{1, 2}, TP: 2, PP: 1}, 2, 1, true, 2},
		{"two nodes: more than pinned (GWKS-582)", Placement{GPUIndexes: []int{0}, TP: 4}, 2, 1, true, 4},
		{"two nodes: dp fills the pins", Placement{GPUIndexes: []int{0, 1}, TP: 2}, 2, 2, false, 0},
		{"pd judges its own roles", Placement{GPUIndexes: []int{0}, TP: 8, PD: &PDPlacement{}}, 1, 1, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckPinnedParallelism(tc.placement, tc.nnodes, tc.dp)
			if !tc.refused {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			code, params := placementProductError(t, err)
			if code != messages.ErrorPlacementParallelCardsMismatch || params["field"] != "placement.tp" || params["required"] != tc.required ||
				params["gpus"] != len(tc.placement.GPUIndexes) || params["nnodes"] != tc.nnodes || params["dp"] != tc.dp {
				t.Fatalf("code %s params %v", code, params)
			}
		})
	}
}
