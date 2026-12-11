//go:build linux && dqlite

package app

import "gpuworks.ai/gpuworks/internal/server/store"

// observedMembersOnlyShrink reports a loss of previously observed members.
// A shorter set whose IDs all came from the previous observation is not a new
// publisher. Callers still run the next proof; a definitive failure can close.
func observedMembersOnlyShrink(previous, current []store.ClusterTransportMember) bool {
	if len(previous) == 0 || len(current) == 0 || len(current) >= len(previous) {
		return false
	}
	seen := make(map[uint64]struct{}, len(previous))
	for _, member := range previous {
		seen[member.ID] = struct{}{}
	}
	for _, member := range current {
		if _, ok := seen[member.ID]; !ok {
			return false
		}
	}
	return true
}

// observedMembersOnlyGrow reports members that joined around an unchanged
// observation: every previously observed member is still there with the same
// record, and there are more. A member that joins holds no material yet and
// publishes none that the proof read; it is no verdict on the proof
// (ADR 0095 decision 16). A changed record of a known member is not growth.
func observedMembersOnlyGrow(previous, current []store.ClusterTransportMember) bool {
	if len(previous) == 0 || len(current) <= len(previous) {
		return false
	}
	now := make(map[uint64]store.ClusterTransportMember, len(current))
	for _, member := range current {
		now[member.ID] = member
	}
	for _, member := range previous {
		if seen, ok := now[member.ID]; !ok || seen != member {
			return false
		}
	}
	return true
}

// materialReplicationFailureInvalidates reports whether a failed pass, probe
// or check closes the member: its outcome is not pending
// (materialPassOutcomeOf). Background contention is not evidence that
// material changed; a pending failure grants no authority and does not
// change the finite lifetime of the last complete proof.
func materialReplicationFailureInvalidates(err error) bool {
	return err != nil && materialPassOutcomeOf(err).closes()
}
