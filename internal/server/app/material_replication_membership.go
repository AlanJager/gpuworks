//go:build linux && dqlite

package app

import (
	"context"
	"errors"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// materialMembershipChanged is a pass, a probe or a restart check that found
// the live member list different at its end from the list it started from.
// A member that joined, left or restarted meanwhile is the next pass's work,
// which starts from the new list, as the change of the list between passes
// is (ADR 0095 decision 16). Only this member's own absence from the list
// closes it.
type materialMembershipChanged struct {
	during     string
	selfAbsent bool
}

func (e *materialMembershipChanged) Error() string {
	if e.selfAbsent {
		return "material membership changed during " + e.during + " and no longer holds this member"
	}
	return "material membership changed during " + e.during
}

// materialMembershipChangedDuring is the failure of a step that observed
// current at its end instead of the list it started from.
func materialMembershipChangedDuring(during string, sourceID uint64, publicURL string, current []store.ClusterTransportMember) error {
	return &materialMembershipChanged{during: during, selfAbsent: localMaterialMemberAbsent(sourceID, publicURL, current)}
}

// A peer restart changes the live member list. That must not close this
// member's business while it is still admitted. Close only when this process
// itself has disappeared from the list.
func localMaterialMemberAbsent(sourceID uint64, publicURL string, members []store.ClusterTransportMember) bool {
	for _, member := range members {
		if member.ID == sourceID && member.EnrollmentOrigin == publicURL {
			return false
		}
	}
	return true
}

// materialPeerStillCurrent checks, after a transfer to member, that the live
// list still holds it as it was when the transfer started. A peer that left
// or moved meanwhile is the next pass's work (decision 16).
func materialPeerStillCurrent(ctx context.Context, st *store.Store, expected store.ClusterIdentity, localKey string, sourceID uint64, publicURL string, member store.ClusterTransportMember) error {
	_, current, err := st.GrantClusterMembership(ctx, expected, localKey)
	if err != nil {
		return err
	}
	for _, candidate := range current {
		if candidate.ID == member.ID && candidate.KeyFingerprint == member.KeyFingerprint && candidate.EnrollmentOrigin == member.EnrollmentOrigin {
			return nil
		}
	}
	return materialMembershipChangedDuring("manifest transfer", sourceID, publicURL, current)
}

// materialPublicationFailure is a publication's refusal as the pass sees it:
// a membership that changed since the peers were verified is the next pass's
// work (decision 16). The store refused it in the same grant that found this
// member live and admitted, so it is never this member's absence.
func materialPublicationFailure(err error) error {
	if errors.Is(err, store.ErrMaterialManifestMembershipChanged) {
		return &materialMembershipChanged{during: "publication"}
	}
	return err
}
