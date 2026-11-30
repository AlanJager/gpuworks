package resourceclaim

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
	cloudstore "gpuworks.ai/gpuworks/internal/server/store/zstack/cloud"
)

// orphanLeaseGrace is how old a lease must be before a missing instance row
// makes it an orphan. BeforeCreate reserves before the controller writes the
// instance rows, so a younger lease may belong to an instance still being
// created; a force delete re-syncs the node at once, and this also gives its
// agent time to tear the container down before the card is handed on.
const orphanLeaseGrace = 10 * time.Minute

// releaseOrphanedLeases releases the leases on these GPUs whose instance no
// longer exists. A lease belongs to the instance it was reserved for, and the
// controller releases it when it retires that instance
// (AfterInstanceTerminal). A force delete, a deployment removed together with
// its model, and a node delete remove instance rows without passing there, so
// their leases outlive the instance; left alone, the next reservation of the
// card fails forever ("no longer matches its resource leases") while the
// scheduler, which reads only instance rows, keeps placing on it. Judging the
// owner at the next reservation covers every path that deletes a row,
// including one added later. The caller holds resourceMu.
func (s *Service) releaseOrphanedLeases(ctx context.Context, host *cloudstore.CloudHost, gpuIDs []string, instanceUUID string) error {
	cutoff := s.now().Add(-orphanLeaseGrace)
	for _, gpuID := range gpuIDs {
		holders, err := s.cloudStore.ActiveCloudResourceLeasesForResource(host.ProviderID, "gpu", gpuID)
		if err != nil {
			return err
		}
		for _, holder := range holders {
			orphan, err := s.orphaned(holder, instanceUUID, cutoff)
			if err != nil {
				return err
			}
			if !orphan {
				continue
			}
			if err := s.releaseCloudResourceLease(ctx, holder.ID); err != nil {
				return fmt.Errorf("release Cloud resource lease %d of removed instance %s: %w", holder.ID, holder.InstanceUUID, err)
			}
		}
	}
	return nil
}

// orphaned reports whether a lease is a settled reservation of an instance
// that no longer exists. A pending reservation or release is not judged here:
// its outcome on the provider is unknown, and it stays protected until it is
// observed.
func (s *Service) orphaned(lease cloudstore.CloudResourceLease, instanceUUID string, cutoff time.Time) (bool, error) {
	if lease.State != cloudstore.CloudLeaseReserved || lease.InstanceUUID == "" || lease.InstanceUUID == instanceUUID || lease.CreatedAt.After(cutoff) {
		return false, nil
	}
	_, err := s.store.InstanceByUUID(lease.InstanceUUID)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	return false, err
}
