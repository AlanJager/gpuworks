package deployment

import (
	"fmt"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// RequestPinnedReplicas refuses a manually placed single-node request that
// pins whole cards on its node and asks for more replicas than those cards
// hold at once (planning.PinnedReplicaShortfallOf): the replicas past them
// would wait for ever. Evaluation reports it beside the replica count;
// create refuses it. A placement that does not parse is reported by the
// step that parses it, and pinned cards too few for even one replica by the
// plan of that replica.
func RequestPinnedReplicas(req *dto.DeployRequest) error {
	if req == nil || IsAutomaticPlacement(req) || req.NNodes > 1 || req.NodeUUID == "" {
		return nil
	}
	placement, err := requestPlacement(req)
	if err != nil {
		return nil //nolint:nilerr // reported by the step that parses the placement
	}
	shortfall := planning.PinnedReplicaShortfallOf(placement, req.VRAMLimitGiB > 0, max(req.Replicas, 1))
	if shortfall == nil || shortfall.Room < 1 {
		return nil
	}
	return shortfall.Error()
}

// CheckPinnedReplicaGrowth refuses growing a single-node deployment from
// replicas to more than the cards an operator pinned it to hold at once.
// Shrinking, or growing a deployment the rule does not bound, is not
// refused: a deployment already past its cards may still come down.
func (s *Service) CheckPinnedReplicaGrowth(dep *store.Deployment, from, to int) error {
	if to <= from {
		return nil
	}
	reqs, err := s.d.Store.DeploymentRequirements(dep.ID)
	if err != nil {
		return internal(fmt.Errorf("deployment %d node requirements: %w", dep.ID, err))
	}
	shortfall := planning.DeploymentPinnedReplicaShortfall(dep, reqs[nodelabel.KeyNode], to)
	if shortfall == nil || shortfall.Room < 1 {
		return nil
	}
	return invalid(shortfall.Error())
}

// CheckEditedPinnedReplicas refuses an edit that leaves a single-node
// deployment running more replicas than the cards an operator pinned it to
// hold at once (planning.DeploymentPinnedReplicaShortfall), judged on the
// deployment as the edit leaves it (next, with the node requirements it then
// has). An edit that changes neither the cards, the parallelism, the node
// nor the memory limit and does not raise the replicas is not refused: a
// deployment already past its cards may still come down, or be edited
// otherwise, without first fixing that.
func CheckEditedPinnedReplicas(was, next *store.Deployment, reqs map[string][]string) error {
	shortfall := planning.DeploymentPinnedReplicaShortfall(next, reqs[nodelabel.KeyNode], max(next.Replicas, 1))
	if shortfall == nil || shortfall.Room < 1 {
		return nil
	}
	unchanged := next.Placement == was.Placement && next.NodeID == was.NodeID && next.VRAMLimitBytes == was.VRAMLimitBytes
	if unchanged && max(next.Replicas, 1) <= max(was.Replicas, 1) {
		return nil
	}
	return invalid(shortfall.Error())
}
