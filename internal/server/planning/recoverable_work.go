package planning

import (
	"sort"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// RecoverableAttempts are the failed attempts of a deployment the controller
// may still recover, as its next reconcile pass finds them: the deployment
// is active, its instances are matched to its units over the nodes it lists
// (MatchUnits, nodeUUIDs by id), the attempts its replicas no longer wait for
// are left behind (UnitMatch.KeptAttempts; the pass retires them), and each
// unit key keeps those Recoverable says, with the retry budget maxAttempts.
// Attempts of a unit the placement no longer has (UnitMatch.Stale) are
// retired too and are not in it. A deployment whose placement does not read
// is not reconciled and recovers nothing. It reads nothing.
//
// Whether the recovery then starts on the node the attempt failed on also
// depends on that node at the time (online, still meeting the deployment's
// requirements, room within the cards the replica had: the controller's
// recoverInPlace), so the attempts are those that may be recovered there.
// The other ranks of a multi-node replica go back to the nodes its unit
// names; only the leader's attempt is in it.
func RecoverableAttempts(dep *store.Deployment, insts []store.Instance, nodeUUIDs map[uint]string, maxAttempts int) []store.Instance {
	if dep.State != store.DeployActive {
		return nil
	}
	pd, err := PDOf(dep.Placement)
	if err != nil {
		return nil
	}
	match := MatchUnits(UnitsOfDeployment(dep, pd, nodeUUIDs), insts, nodeUUIDs, dep.PlacementStrategy)
	match, _ = match.KeptAttempts(insts)
	keys := make([]string, 0, len(match.Failed))
	for key := range match.Failed {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out []store.Instance
	for _, key := range keys {
		out = append(out, Recoverable(key, match.Failed[key], insts, maxAttempts)...)
	}
	return out
}

// RecoverableByNode counts, by the node each failed on, the failed attempts
// of rows' deployments the controller may still recover
// (RecoverableAttempts): store.NodeWork.RecoverableInstances. It is the
// store.RecoveryRule.Count the server reads the work of the fleet with. It
// reads nothing.
func RecoverableByNode(rows store.RecoveryRows, maxAttempts int) map[uint]int {
	byDeployment := make(map[uint][]store.Instance, len(rows.Deployments))
	for _, inst := range rows.Instances {
		byDeployment[inst.DeploymentID] = append(byDeployment[inst.DeploymentID], inst)
	}
	out := map[uint]int{}
	for i := range rows.Deployments {
		dep := &rows.Deployments[i]
		// The nodes this deployment lists, as the controller reads them.
		listed := map[uint]string{}
		for _, id := range dep.NodeIDList() {
			if uuid := rows.NodeUUIDs[id]; uuid != "" {
				listed[id] = uuid
			}
		}
		for _, inst := range RecoverableAttempts(dep, byDeployment[dep.ID], listed, maxAttempts) {
			if inst.NodeID != 0 {
				out[inst.NodeID]++
			}
		}
	}
	return out
}
