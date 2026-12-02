package store

import (
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// RecoveryRows is what the rule of which failed instances the controller may
// still recover in place reads (planning.RecoverableByNode): every active
// deployment that has a failed leader (a failed instance that is not a
// follower rank), all the instances of each, and the UUIDs of the nodes each
// lists, by node id. A deployment with no failed leader recovers nothing and
// is not in it.
//
// The rule cannot be a condition of the fleet query. It matches the
// instances to the deployment's units and launches by the unit key each
// instance recorded at launch (Instance.ScheduleExpl), and counts the
// launches refused for a taken port apart (Instance.RuntimeFailure); both are
// JSON snapshots that SQL does not look into (ADR 0032, the
// store_sql_json_lines budget). So the store reads these rows by typed
// columns and indexes, and the rule decodes them with their own types.
type RecoveryRows struct {
	// Deployments are ordered by id.
	Deployments []Deployment
	// Instances are every instance of those deployments, followers included.
	Instances []Instance
	// NodeUUIDs are the UUIDs of the nodes the deployments list
	// (Deployment.NodeIDList) that exist, by id.
	NodeUUIDs map[uint]string
}

// RecoverableCount counts, by node id, the failed instances among rows that
// the controller may still start again on the node they failed on
// (planning.RecoverableByNode). It reads nothing and is called after the
// read transaction ends.
type RecoverableCount func(rows RecoveryRows) map[uint]int

// recoveryDeploymentsQuery selects the active deployments that have a
// failed leader, in id order: the failed instances found through
// idx_instances_state, each deployment by its primary key
// (TestNodeWorkQueryPlans). A row whose headless column was never written
// reads as a leader, as it does in Go.
func recoveryDeploymentsQuery() (string, []any) {
	return `SELECT * FROM deployments WHERE desired_state = ? AND id IN
	(SELECT deployment_id FROM instances WHERE state = ? AND headless IS NOT ?) ORDER BY id`,
		[]any{DeployActive, proto.InstFailed, true}
}

// recoveryInstancesQuery selects every instance of the deployments ids, each
// deployment's through idx_instances_deployment_id.
func recoveryInstancesQuery(ids []uint) (string, []any) {
	return `SELECT * FROM instances WHERE deployment_id IN ?`, []any{ids}
}

// recoveryNodesQuery selects the id and UUID of the nodes ids, by primary
// key.
func recoveryNodesQuery(ids []uint) (string, []any) {
	return `SELECT id, uuid FROM nodes WHERE id IN ?`, []any{ids}
}

// readRecoveryRows reads RecoveryRows inside tx, the read transaction of the
// fleet query, so the rows and the active instances are one snapshot: a
// replica recovered between two separate reads would count neither as
// active nor as recoverable.
func readRecoveryRows(tx *gorm.DB) (RecoveryRows, error) {
	var out RecoveryRows
	query, args := recoveryDeploymentsQuery()
	if err := tx.Raw(query, args...).Scan(&out.Deployments).Error; err != nil {
		return RecoveryRows{}, err
	}
	if len(out.Deployments) == 0 {
		return out, nil
	}
	ids := make([]uint, len(out.Deployments))
	listed := map[uint]bool{}
	var nodes []uint
	for i := range out.Deployments {
		ids[i] = out.Deployments[i].ID
		for _, id := range out.Deployments[i].NodeIDList() {
			if id != 0 && !listed[id] {
				listed[id] = true
				nodes = append(nodes, id)
			}
		}
	}
	query, args = recoveryInstancesQuery(ids)
	if err := tx.Raw(query, args...).Scan(&out.Instances).Error; err != nil {
		return RecoveryRows{}, err
	}
	out.NodeUUIDs = make(map[uint]string, len(nodes))
	if len(nodes) == 0 {
		return out, nil
	}
	var named []struct {
		ID   uint
		UUID string
	}
	query, args = recoveryNodesQuery(nodes)
	if err := tx.Raw(query, args...).Scan(&named).Error; err != nil {
		return RecoveryRows{}, err
	}
	for _, n := range named {
		out.NodeUUIDs[n.ID] = n.UUID
	}
	return out, nil
}
