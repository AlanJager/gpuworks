//go:build linux && dqlite

package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// materialReceiptGrantPurpose labels the group grant's write transaction in
// the cluster grant diagnostics, beside the transport and private grants.
const materialReceiptGrantPurpose = "material_receipt_grant"

// observeAndRecordVerifiedMaterialReceipts is the group grant with the
// membership grant's retry rule: an attempt the database did not answer is
// repeated as a complete observe-write-observe sequence, and a verdict is
// returned as it is.
func (s *Store) observeAndRecordVerifiedMaterialReceipts(ctx context.Context, bound ClusterIdentity, live func(context.Context) ([]cluster.Member, error), expected ClusterIdentity, key string, peer ClusterTransportMember, rows []MaterialRemoteReceipt) ([]ClusterTransportMember, error) {
	if live == nil {
		return nil, errors.New("live native cluster membership is unavailable")
	}
	if expected.ClusterID != bound.ClusterID || expected.CAFingerprint != bound.CAFingerprint || expected.Protocol != bound.Protocol {
		return nil, ErrClusterIdentityConflict
	}
	phase := "validation"
	var members []ClusterTransportMember
	err := repeatInterruptedClusterGrant(ctx, time.Now().UTC(), &phase, func(observeLimit func() time.Duration) error {
		var err error
		members, err = s.attemptVerifiedMaterialReceipts(ctx, live, expected, key, peer, rows, observeLimit, &phase)
		return err
	})
	if err != nil {
		return nil, err
	}
	return members, nil
}

func (s *Store) attemptVerifiedMaterialReceipts(ctx context.Context, live func(context.Context) ([]cluster.Member, error), expected ClusterIdentity, key string, peer ClusterTransportMember, rows []MaterialRemoteReceipt, observeLimit func() time.Duration, phase *string) ([]ClusterTransportMember, error) {
	*phase = "live_before"
	before, err := observeLiveClusterMembers(ctx, live, observeLimit())
	if err != nil {
		return nil, err
	}
	before, err = normalizeLiveClusterMembers(before)
	if err != nil {
		return nil, err
	}
	*phase = "receipt_grant"
	members, err := s.recordVerifiedMaterialReceiptGroup(ctx, expected, key, peer, rows, before)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	*phase = "live_after"
	after, err := observeLiveClusterMembers(ctx, live, observeLimit())
	if err != nil {
		return nil, err
	}
	after, err = normalizeLiveClusterMembers(after)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(before, after) {
		return nil, errClusterMembershipChanged
	}
	return members, ctx.Err()
}

// recordVerifiedMaterialReceiptGroup is the guarded write of one group: this
// member's grant, the exact peer bound against the observed membership, the
// group's receipts, and the final checks that nothing the grant rests on moved.
// The writer guard checks it like every material fact a serving member records.
func (s *Store) recordVerifiedMaterialReceiptGroup(ctx context.Context, expected ClusterIdentity, key string, peer ClusterTransportMember, rows []MaterialRemoteReceipt, live []cluster.Member) ([]ClusterTransportMember, error) {
	var members []ClusterTransportMember
	err := s.servingClusterWriteTransaction(context.WithValue(ctx, clusterGrantPurposeKey{}, materialReceiptGrantPurpose), func(tx *gorm.DB) error {
		phase, actual, current, err := readClusterMaterialGrantInput(tx, key)
		if err != nil {
			return err
		}
		if actual.ClusterID != expected.ClusterID || actual.CAFingerprint != expected.CAFingerprint || actual.Protocol != expected.Protocol {
			return ErrClusterIdentityConflict
		}
		granted, err := grantClusterMaterials(tx, current)
		if err != nil {
			return err
		}
		revision, admissions, err := readClusterTransportGrantSnapshot(tx)
		if err != nil {
			return err
		}
		bound, peerBefore, err := bindVerifiedMaterialPeer(live, admissions, peer)
		if err != nil {
			return err
		}
		if err := recordMissingMaterialReceipts(tx, rows); err != nil {
			return err
		}
		finalRevision, finalAdmissions, err := readClusterTransportGrantSnapshot(tx)
		if err != nil {
			return err
		}
		_, peerAfter, err := bindVerifiedMaterialPeer(live, finalAdmissions, peer)
		if err != nil {
			return err
		}
		if finalRevision != revision || requireClusterMaterialGrantValue(peerBefore, peerAfter) != nil {
			return materialPeerChanged(peer)
		}
		if err := requireClusterMaterialGrantRecordedAndPhase(tx, ctx, granted, phase); err != nil {
			return err
		}
		members = bound
		return nil
	})
	if err != nil {
		return nil, err
	}
	return members, nil
}

// bindVerifiedMaterialPeer binds the observed membership and returns it with
// the peer's admission, when the binding holds the peer's exact identity,
// public key and enrollment origin.
func bindVerifiedMaterialPeer(live []cluster.Member, admissions []ClusterAdmission, peer ClusterTransportMember) ([]ClusterTransportMember, ClusterAdmission, error) {
	members, err := bindLiveClusterAdmissions(live, admissions)
	if err != nil {
		return nil, ClusterAdmission{}, err
	}
	if !slices.ContainsFunc(members, func(member ClusterTransportMember) bool {
		return member.ID == peer.ID && member.KeyFingerprint == peer.KeyFingerprint && member.EnrollmentOrigin == peer.EnrollmentOrigin
	}) {
		return nil, ClusterAdmission{}, materialPeerChanged(peer)
	}
	for _, admission := range admissions {
		if admission.KeyFingerprint == peer.KeyFingerprint && admission.RevokedAt == nil {
			return members, admission, nil
		}
	}
	return nil, ClusterAdmission{}, materialPeerChanged(peer)
}

func materialPeerChanged(peer ClusterTransportMember) error {
	return fmt.Errorf("material member %d changed during transfer", peer.ID)
}
