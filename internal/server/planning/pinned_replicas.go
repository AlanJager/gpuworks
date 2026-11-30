package planning

import (
	"slices"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// PinnedReplicaShortfall is a single-node deployment whose operator pinned
// its whole cards on one node and asked for more replicas than those cards
// hold at once: every replica takes PerReplica of the same pinned cards, so
// the replicas past Room never start, whatever else is free on the node.
type PinnedReplicaShortfall struct {
	GPUs       []int
	PerReplica int
	Replicas   int
	Room       int
}

// leastCardsPerReplica is the fewest whole cards one replica of placement
// takes: its stated TP×PP, or its pipeline stages when the scheduler sizes
// TP. Data parallelism, stated in the launch settings, can only add to it,
// so a shortfall judged on this is never a false one.
func leastCardsPerReplica(placement Placement) int {
	spec := placement.Parallelism(1)
	if spec.Stated() {
		return spec.World()
	}
	return spec.MinimumGPUs()
}

// PinnedReplicaShortfallOf judges replicas of a single-node deployment
// placed on one node with placement. Only an operator's pinned cards
// (Placement.OperatorPinned) bound the replicas: the scheduler picks any
// other deployment's cards. A memory-limited replica shares cards, so its
// cards bound nothing. Nil when the replicas fit.
func PinnedReplicaShortfallOf(placement Placement, memoryLimited bool, replicas int) *PinnedReplicaShortfall {
	if memoryLimited || placement.PD != nil || !placement.OperatorPinned() {
		return nil
	}
	per := leastCardsPerReplica(placement)
	if per <= 0 {
		return nil
	}
	gpus := slices.Clone(placement.GPUIndexes)
	slices.Sort(gpus)
	gpus = slices.Compact(gpus)
	room := len(gpus) / per
	if replicas <= room {
		return nil
	}
	return &PinnedReplicaShortfall{GPUs: gpus, PerReplica: per, Replicas: replicas, Room: room}
}

// DeploymentPinnedReplicaShortfall is PinnedReplicaShortfallOf for a stored
// single-node deployment with replicas, whose node requirements name nodes.
// The pinned cards are on its one named node; a deployment that names no
// node or several is not judged.
func DeploymentPinnedReplicaShortfall(dep *store.Deployment, nodes []string, replicas int) *PinnedReplicaShortfall {
	if dep == nil || dep.NNodes > 1 || len(nodes) != 1 {
		return nil
	}
	placement, err := ParsePlacement(dep.Placement)
	if err != nil {
		return nil
	}
	return PinnedReplicaShortfallOf(placement, dep.VRAMLimitBytes > 0, replicas)
}

// On is the shortfall on the node the cards are pinned on: nil when its
// vendor shares one of those cards by memory (accelerator.SharedByMemory),
// where whole-card replicas without a memory limit are admitted by their
// share of the card and several fit on one, so the cards' count bounds
// nothing. What a vendor does is its definition's to say; a node not known
// is judged on the cards' count alone.
func (s *PinnedReplicaShortfall) On(node *store.Node) *PinnedReplicaShortfall {
	if s == nil || node == nil {
		return s
	}
	for _, gpu := range node.OwnedGPUs() {
		if slices.Contains(s.GPUs, gpu.Index) && accelerator.SharedByMemory(node.VendorOf(gpu)) {
			return nil
		}
	}
	return s
}

// params are the shortfall's figures as both its product error and its
// scheduler reason state them.
func (s PinnedReplicaShortfall) params() map[string]any {
	return map[string]any{
		"gpus": slices.Clone(s.GPUs), "per_replica": s.PerReplica, "replicas": s.Replicas, "maximum": s.Room,
	}
}

// Error is the shortfall as a create, an evaluation or a scale order refuses
// it (messages.ErrorPinnedGPUsTooFew).
func (s PinnedReplicaShortfall) Error() *messages.ProductError {
	return messages.NewProductError(messages.ErrorPinnedGPUsTooFew,
		"the pinned GPUs hold fewer replicas than requested", s.params())
}

// Reason is the shortfall as the controller records it for the replicas
// that cannot start on node (scheduler.ReasonPinnedGPUsTooFew).
func (s PinnedReplicaShortfall) Reason(node *store.Node) scheduler.Reason {
	params := s.params()
	params["node"] = node.DisplayName()
	return scheduler.Reason{Code: scheduler.ReasonPinnedGPUsTooFew, Params: params}
}
