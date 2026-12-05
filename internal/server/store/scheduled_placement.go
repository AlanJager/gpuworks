package store

import (
	"context"

	"gorm.io/gorm"
)

// ScheduleDeploymentReplicaUnits is SetDeploymentReplicaUnits for the
// scheduling controller: moving a multi-node deployment's replicas onto other
// nodes (node failover, its undoing, drain moves, an automatic re-pick) is a
// placement, so it commits only while this process's scheduling generation is
// current (commitSchedulingDecision, ADR 0109 decision 2). A term another
// member's term has superseded gets ErrStaleSchedulingGeneration and writes
// nothing; the member that leads now decides where the replicas go. The
// transaction holds the writer for at most schedulingTransactionTimeout.
func (s *Store) ScheduleDeploymentReplicaUnits(ctx context.Context, id uint, patch ReplicaUnitsPatch) error {
	ctx, cancel := context.WithTimeout(ctx, schedulingTransactionTimeout)
	defer cancel()
	err := s.commitSchedulingDecision(ctx, func(tx *gorm.DB) error {
		return setDeploymentReplicaUnits(tx, id, patch)
	})
	if err == nil {
		s.Bus.PublishChange("deployment", uintKey(id), "replicas")
	}
	return err
}

// ScheduleDeploymentPlacement is SetDeploymentPlacement for the scheduling
// controller (a PD deployment's units moved to other nodes), fenced as
// ScheduleDeploymentReplicaUnits is.
func (s *Store) ScheduleDeploymentPlacement(ctx context.Context, id uint, placement, nodeIDs string, nodeID uint) error {
	ctx, cancel := context.WithTimeout(ctx, schedulingTransactionTimeout)
	defer cancel()
	err := s.commitSchedulingDecision(ctx, func(tx *gorm.DB) error {
		return setDeploymentPlacement(tx, id, placement, nodeIDs, nodeID)
	})
	if err == nil {
		s.Bus.PublishChange("deployment", uintKey(id), "placement")
	}
	return err
}

func setDeploymentPlacement(tx *gorm.DB, id uint, placement, nodeIDs string, nodeID uint) error {
	return tx.Model(&Deployment{}).Where("id = ?", id).Updates(map[string]any{"placement": placement, "node_ids": nodeIDs, "node_id": nodeID}).Error
}
