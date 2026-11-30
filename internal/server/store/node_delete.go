package store

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// NodeReferenceError is a refused node deletion: the deployments that run an
// instance on the node or name it among their nodes (Deployment.NodeID,
// NodeIDs). errors.Is(err, ErrReferenced) holds.
type NodeReferenceError struct {
	Deployments []DeploymentReference
}

func (e *NodeReferenceError) Error() string {
	return fmt.Sprintf("%v: node is used by %d deployment(s)", ErrReferenced, len(e.Deployments))
}

func (e *NodeReferenceError) Unwrap() error { return ErrReferenced }

// AllIdle reports whether every deployment that uses the node is stopped with
// no instance row left anywhere (DeploymentReference.Idle).
func (e *NodeReferenceError) AllIdle() bool { return allIdle(e.Deployments) }

// nodeLeavingStates are the instance states that do not keep a node: a row
// only waiting to be removed from it (a replica moved away while it was
// offline keeps its row until the node confirms) goes with the node.
var nodeLeavingStates = []string{proto.InstRemoving, proto.InstPendingRemoval}

// nodeReferences lists the deployments that use node n in tx: those with an
// instance on it that is not only leaving, and those that name it among their
// nodes. A deployment naming a node that no longer exists is one the
// controller cannot reconcile, start or tear down any more
// (Controller.reconcileDeployment reads its node first), so naming is use
// even when nothing runs. An unreadable node list names every node
// (deploymentReferencesNode fails closed). Deleting a node is an operator's
// action, not a per-event path; the deployments' node columns are read whole.
func nodeReferences(tx *gorm.DB, n Node) ([]DeploymentReference, error) {
	var running []uint
	if err := tx.Model(&Instance{}).Where("node_id = ? AND state NOT IN ?", n.ID, nodeLeavingStates).
		Distinct().Pluck("deployment_id", &running).Error; err != nil {
		return nil, err
	}
	var placed []Deployment
	if err := tx.Select("ID", "NodeID", "NodeIDs").Find(&placed).Error; err != nil {
		return nil, err
	}
	using := map[uint]bool{}
	for _, id := range running {
		using[id] = true
	}
	for _, dep := range placed {
		if deploymentReferencesNode(dep, n.ID) {
			using[dep.ID] = true
		}
	}
	if len(using) == 0 {
		return nil, nil
	}
	ids := make([]uint, 0, len(using))
	for id := range using {
		ids = append(ids, id)
	}
	return deploymentReferences(tx, func(q *gorm.DB) *gorm.DB { return q.Where("id IN ?", ids) })
}

// DeleteNode removes a node no deployment uses (DeleteNodeAndDeployments).
func (s *Store) DeleteNode(uuid string) error {
	_, err := s.DeleteNodeAndDeployments(uuid, false)
	return err
}

// DeleteNodeAndDeployments removes a node and clears records that point at
// it; its name stays behind in DeletedNode for the statistics it leaves.
// A node any deployment uses (nodeReferences) is refused with a
// *NodeReferenceError listing them. With withIdleDeployments those
// deployments go too, in the same transaction, when every one of them is
// stopped with no instance row left; any other still refuses the whole
// deletion, since its instances must be removed through the
// deployment/controller path first (GWKS-558). It returns the deployments it
// deleted.
func (s *Store) DeleteNodeAndDeployments(uuid string, withIdleDeployments bool) ([]DeploymentReference, error) {
	var nodeID uint
	var removals []InstanceEvent
	var gone map[uint]deletedDeployment
	var deleted []DeploymentReference
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var n Node
		err := tx.Where("uuid = ?", uuid).First(&n).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		refs, err := nodeReferences(tx, n)
		if err != nil {
			return err
		}
		if len(refs) > 0 {
			refused := &NodeReferenceError{Deployments: refs}
			if !withIdleDeployments || !refused.AllIdle() {
				return refused
			}
			gone, deleted = make(map[uint]deletedDeployment, len(refs)), refs
			for _, ref := range refs {
				if gone[ref.ID], err = deleteDeploymentTx(tx, ref.ID); err != nil {
					if errors.Is(err, ErrNotFound) {
						// Somebody deleted it since it was listed: the node
						// is still there, so this is a changed state, not a
						// missing node.
						return ErrStateChanged
					}
					return err
				}
			}
		}
		// Any instance left on the node that is not only leaving belongs to
		// no deployment row; it still keeps the node.
		var instanceCount int64
		if err := tx.Model(&Instance{}).Where("node_id = ? AND state NOT IN ?", n.ID, nodeLeavingStates).Count(&instanceCount).Error; err != nil {
			return err
		}
		if instanceCount > 0 {
			return fmt.Errorf("node %s has %d instance(s); stop deployments before deleting the node", uuid, instanceCount)
		}
		var leaving []Instance
		if err := tx.Where("node_id = ? AND state IN ?", n.ID, nodeLeavingStates).Find(&leaving).Error; err != nil {
			return err
		}
		for i := range leaving {
			removed, err := deleteInstanceRecords(tx, &leaving[i])
			if err != nil {
				return err
			}
			removals = append(removals, removed...)
		}
		if err := checkNoCacheDeletion(tx.Where("node_id = ?", n.ID)); err != nil {
			return err
		}
		if err := deleteNodeStorageRecords(tx, n.ID); err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", n.ID).Delete(&ModelFile{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", n.ID).Delete(&ImageNode{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", n.ID).Delete(&ProviderBootstrapToken{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", n.ID).Delete(&NodeSSHCredential{}).Error; err != nil {
			return err
		}
		if err := tx.Model(&ProviderInstance{}).Where("node_id = ?", n.ID).Update("node_id", 0).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", n.ID).Delete(&NetworkAttachment{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", n.ID).Delete(&GPU{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", n.ID).Delete(&CardHealthEpisode{}).Error; err != nil {
			return err
		}
		if err := rememberDeletedNode(tx, n, time.Now().UTC()); err != nil {
			return err
		}
		if err := forgetSlurmListedNode(tx, n); err != nil {
			return err
		}
		if err := tx.Delete(&Node{}, n.ID).Error; err != nil {
			return err
		}
		nodeID = n.ID
		return nil
	})
	if err != nil {
		return nil, err
	}
	for depID, rows := range gone {
		s.publishDeletedDeployment(depID, rows)
	}
	for _, ev := range removals {
		s.observe(ev, nil)
	}
	s.publishNode(uuid, fmt.Sprintf("deleted:%d", nodeID))
	s.publishNodeFleet(nodeID, NodeDeleted)
	return deleted, nil
}

// NodeDeploymentReferences lists the deployments that use node nodeID
// (nodeReferences): what a deletion of the node would be refused for.
func (s *Store) NodeDeploymentReferences(nodeID uint) ([]DeploymentReference, error) {
	var out []DeploymentReference
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		out, err = nodeReferences(tx, Node{ID: nodeID})
		return err
	})
	return out, err
}
