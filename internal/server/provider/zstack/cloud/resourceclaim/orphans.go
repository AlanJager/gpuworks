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
// instance rows (controller/unit_launch.go), so a younger lease may belong to
// an instance still being created. It counts from the reservation, not from
// the instance's removal, so it gives a removed instance's container no time
// of its own.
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
			// The orphan's node may have been deleted and the host enrolled again
			// under a new node: its ownership note is this node's (the note
			// names only the server), so the release does not depend on a node
			// row that is gone.
			if err := s.releaseCloudResourceLeaseFor(ctx, holder.ID, host.NodeUUID); err != nil {
				return fmt.Errorf("release Cloud resource lease %d of removed instance %s: %w", holder.ID, holder.InstanceUUID, err)
			}
		}
	}
	return nil
}

// orphaned reports whether a lease belongs to an instance that no longer
// exists. A settled reservation qualifies, and so does a release a refused or
// unanswered Cloud write left pending: nothing else resumes it, and the card
// would stay locked behind it. A pending reservation is not judged: whether
// the Cloud disabled the card is unknown, and it stays protected until it is
// observed.
func (s *Service) orphaned(lease cloudstore.CloudResourceLease, instanceUUID string, cutoff time.Time) (bool, error) {
	switch lease.State {
	case cloudstore.CloudLeaseReserved, cloudstore.CloudLeaseReleasePending:
	default:
		return false, nil
	}
	if lease.InstanceUUID == "" || lease.InstanceUUID == instanceUUID || lease.CreatedAt.After(cutoff) {
		return false, nil
	}
	_, err := s.store.InstanceByUUID(lease.InstanceUUID)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	return false, err
}
