package deployment

import (
	"errors"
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
func (s *Service) RequestPinnedReplicas(req *dto.DeployRequest) error {
	if req == nil || IsAutomaticPlacement(req) || req.NNodes > 1 || req.NodeUUID == "" {
		return nil
	}
	placement, err := requestPlacement(req)
	if err != nil {
		return nil //nolint:nilerr // reported by the step that parses the placement
	}
	shortfall := planning.PinnedReplicaShortfallOf(placement, req.VRAMLimitGiB > 0, max(req.Replicas, 1))
	return s.refusePinnedShortfall(shortfall, req.NodeUUID)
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
	named := reqs[nodelabel.KeyNode]
	shortfall := planning.DeploymentPinnedReplicaShortfall(dep, named, to)
	if shortfall == nil {
		return nil
	}
	return s.refusePinnedShortfall(shortfall, named[0])
}

// CheckEditedPinnedReplicas refuses an edit that leaves a single-node
// deployment running more replicas than the cards an operator pinned it to
// hold at once (planning.DeploymentPinnedReplicaShortfall), judged on the
// deployment as the edit leaves it (next, with the node requirements it then
// has). An edit that changes neither the cards, the parallelism, the node
// nor the memory limit and does not raise the replicas is not refused: a
// deployment already past its cards may still come down, or be edited
// otherwise, without first fixing that.
func (s *Service) CheckEditedPinnedReplicas(was, next *store.Deployment, reqs map[string][]string) error {
	named := reqs[nodelabel.KeyNode]
	shortfall := planning.DeploymentPinnedReplicaShortfall(next, named, max(next.Replicas, 1))
	if shortfall == nil {
		return nil
	}
	unchanged := next.Placement == was.Placement && next.NodeID == was.NodeID && next.VRAMLimitBytes == was.VRAMLimitBytes
	if unchanged && max(next.Replicas, 1) <= max(was.Replicas, 1) {
		return nil
	}
	return s.refusePinnedShortfall(shortfall, named[0])
}

// refusePinnedShortfall is the refusal of shortfall, judged on the node the
// cards are pinned on (PinnedReplicaShortfall.On), which is read only for a
// shortfall the cards' count already found. A node that is not known is
// reported by the step that looks it up.
func (s *Service) refusePinnedShortfall(shortfall *planning.PinnedReplicaShortfall, nodeUUID string) error {
	if shortfall == nil || shortfall.Room < 1 {
		return nil
	}
	node, err := s.d.Store.NodeWithGPUs(nodeUUID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return internal(fmt.Errorf("node %s: %w", nodeUUID, err))
	}
	if shortfall.On(node) == nil {
		return nil
	}
	return invalid(shortfall.Error())
}
