package planning

import (
	"fmt"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
)

// CheckPinnedParallelism refuses stated degrees that do not fit the cards
// the placement pins (PLACEMENT_PARALLEL_CARDS_MISMATCH on placement.tp), so
// a pinned card is never left idle without a word and a degree never needs
// more cards than are pinned. Before, a degree smaller than the pins ran on
// a subset of them, and a larger one came back from the engine as a
// topology error.
//
// Across nodes every rank runs on its node's pins: TP×PP×DP over the whole
// deployment must equal the cards pinned on each node times nnodes. On one
// node the pins are the pool the replicas take their cards from, one
// replica's TP×PP×DP each (GWKS-572, PinnedReplicaShortfallOf bounds how
// many): the pinned count must be a whole number of replicas' worth.
//
// Nothing is judged without pinned cards, without a stated TP (the degree
// is then derived from the pins), or for a PD placement, whose roles carry
// their own degrees and pins (ValidatePD). dp is the launch's data-parallel
// degree, one when it states none.
func CheckPinnedParallelism(p Placement, nnodes, dp int) error {
	pinned := len(p.GPUIndexes)
	if pinned == 0 || p.TP < 1 || p.PD != nil {
		return nil
	}
	spec := parallelism.Spec{TP: p.TP, PP: p.PP, DP: dp, NNodes: nnodes}.Normalized()
	required := spec.TP * spec.PP * spec.DP
	fits := required == pinned*spec.NNodes
	if spec.NNodes == 1 {
		fits = pinned%required == 0
	}
	if fits {
		return nil
	}
	return messages.NewProductError(messages.ErrorPlacementParallelCardsMismatch,
		fmt.Sprintf("tensor parallel %d × pipeline parallel %d × data parallel %d needs %d GPUs, which does not fit the %d pinned on each of %d node(s)",
			spec.TP, spec.PP, spec.DP, required, pinned, spec.NNodes),
		map[string]any{"field": "placement.tp", "tp": spec.TP, "pp": spec.PP, "dp": spec.DP,
			"gpus": pinned, "nnodes": spec.NNodes, "required": required, "pinned": pinned * spec.NNodes})
}
