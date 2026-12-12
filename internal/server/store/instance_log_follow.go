package store

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/proto"
)

// EventKindLog is the kind of a timeline entry about the collection of an
// instance's log, as opposed to the instance's own state: the readers that
// derive an instance's state from its timeline read "state" entries only.
const EventKindLog = "log"

// RecordInstanceLogFollow writes the timeline entry of a log-follow end that
// the agent of node nodeID reported for one of its instances: for
// proto.ErrorLogFollowBroken, an entry with that code and its parameters
// (runtime, restarts), so a gap in the instance's collected log has its
// reason where the user looks. The agent reports once per break. Any other
// code, an instance that is gone, and an instance of another node write
// nothing. A failed write is returned.
func (s *Store) RecordInstanceLogFollow(nodeID uint, report proto.InstanceLogFollow) error {
	if report.End.Code != proto.ErrorLogFollowBroken {
		return nil
	}
	inst, err := s.InstanceByUUID(report.UUID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if inst.NodeID != nodeID {
		return nil
	}
	ev := instanceEventOf(s.db, inst)
	params := map[string]any{"runtime": report.End.Runtime, "restarts": report.End.Restarts}
	if err := addEventTo(s.db, inst.TenantID, &ev, EventKindLog, report.End.Code, params); err != nil {
		return err
	}
	s.observe(ev, nil)
	return nil
}
