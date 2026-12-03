package store

import (
	"encoding/json"
	"errors"
	"slices"

	"gpuworks.ai/gpuworks/internal/proto"
)

// errInstanceAttemptMoved is a terminal report's guarded update refused
// because the row's container identity changed between the read and the
// write: the report is decided again against a fresh read.
var errInstanceAttemptMoved = errors.New("instance attempt changed while a terminal report was applied")

// instanceStatusRereads bounds how often a terminal report is decided again
// after the row's container identity moved under it. Each reread follows a
// write by another report of the same instance, so a few are plenty; past
// them the report is left unapplied, as any refused report is.
const instanceStatusRereads = 3

// applyInstanceStatusRead applies st to the row read returns, reading it again
// when a terminal report's guarded update found the attempt changed.
func (s *Store) applyInstanceStatusRead(read func() (*Instance, error), st proto.InstanceStatus) error {
	for range instanceStatusRereads {
		inst, err := read()
		if err != nil {
			return err
		}
		if err := s.updateInstanceStatus(inst, st); !errors.Is(err, errInstanceAttemptMoved) {
			return err
		}
	}
	return nil
}

// terminalAttemptGuarded reports whether st is a terminal report that names
// the container it ended, against a row a later attempt could hold. Only such
// a report is ordered against the row's attempt (ADR 0110 decision 9): a
// failed or stopped report queued in an ended session can be written after the
// desired-state replay restarted the instance on the new session, and must not
// turn the restarted row failed or stopped. A report without a container (an
// attempt that failed before it had one, an agent that does not say) and a row
// the server already took out of service apply as before.
func terminalAttemptGuarded(inst *Instance, st proto.InstanceStatus) bool {
	return st.ContainerID != "" && slices.Contains(proto.InstanceFinishedStates(), st.State) &&
		proto.InstanceFillsReplica(inst.State)
}

// terminalEndsAnotherAttempt reports whether a guarded terminal report names
// a container other than the one the row holds. The row's attempt is known by
// the two identities it already stores: the container the agent last reported
// for it (container_id, which may be the instance's container name) and the
// immutable container ID the agent last observed (runtime_observation). The
// report belongs to the row's attempt when it names either; it belongs to
// another when the row has an observed container and the report names neither.
// A row with no observed container cannot tell, so the report applies.
func terminalEndsAnotherAttempt(inst *Instance, st proto.InstanceStatus) bool {
	if !terminalAttemptGuarded(inst, st) || st.ContainerID == inst.ContainerID {
		return false
	}
	observed := observedContainerID(inst.RuntimeObservation)
	return observed != "" && observed != st.ContainerID
}

// observedContainerID is the immutable container ID of the row's runtime
// observation, empty when the row has none or the container was not observed.
func observedContainerID(raw string) string {
	if raw == "" {
		return ""
	}
	var observation proto.InstanceRuntimeObservation
	if json.Unmarshal([]byte(raw), &observation) != nil || observation.Container.Status != proto.ObservationObserved {
		return ""
	}
	return observation.Container.ContainerID
}

// recordEarlierAttemptTerminal writes the timeline event of a terminal report
// that ended a container the row no longer holds. The event says what the
// agent reported (the attempt did end, with this reason); the row keeps the
// attempt that replaced it, so its state, failure and claims are untouched.
func (s *Store) recordEarlierAttemptTerminal(inst *Instance, st proto.InstanceStatus) {
	params := WithEventFailure(map[string]any{
		"state": st.State, "phase": st.Phase, "detail": st.Message, "container_id": st.ContainerID,
		"progress": st.Progress, "bytes_done": st.BytesDone, "bytes_total": st.BytesTotal, "rate_bps": st.RateBPS,
	}, st.RuntimeFailure)
	s.AddInstanceEventCode(inst, "state", instanceEventStatusUpdated, params)
}
