//go:build linux && dqlite

package app

import "gpuworks.ai/gpuworks/internal/server/store"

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
