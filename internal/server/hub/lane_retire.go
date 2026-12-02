package hub

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
)

// A data lane the hub stops using is retired instead of closed when its agent
// declared proto.CapDataLaneRetire (ADR 0096), so the inference streams
// (tunnel) already open on it run to their own end:
//
//   - the lane is taken off its session first, so dataLaneRoute no longer
//     sees it and no new stream opens on it;
//   - a lane.retire stream tells the agent, on the retired lane itself, to
//     dial a new one;
//   - every other stream open on it is reset (only tunnel survives), and a
//     stream the agent opens on it afterwards is reset at accept;
//   - it closes once no stream is left, looked at once a second. There is no
//     time limit and no GoAway: go-yamux closes a whole session on receiving
//     a normal GoAway, which would end the streams being kept.
//
// Four moments retire a lane: this member stops leading the database
// (DropSessions), a new ctrl session replaces the node's session (register),
// a new data lane replaces the session's lane (attachData), and the ctrl
// connection ends by itself while the lane is still the session's
// (watchData), as when a relay moves to the new leader before this member
// observes the change. A session
// whose agent did not declare the capability keeps closing its lane there.
// The lane's WebSocket stays bound to the session work (ServeWS), and
// serveDataLane keeps waiting on its CloseChan, so StopSessions and process
// exit still close a retired lane.

// Reasons a lane retires, as logged.
const (
	retireLeaderChanged   = "leader_changed"
	retireSessionReplaced = "session_replaced"
	retireLaneReplaced    = "lane_replaced"
	retireSessionClosed   = "session_closed"
)

// laneRetireNoticeTimeout bounds opening the lane.retire stream, which comes
// before the lane's other streams are reset. Opening a stream on a healthy
// lane takes one round trip; one that cannot within it is not healthy, is
// still retired, and ends when its keepalive fails or its streams do.
const laneRetireNoticeTimeout = 2 * time.Second

// laneRetirePoll is how often a retired lane is checked for open streams; a
// test shortens it.
var laneRetirePoll atomic.Int64 // time.Duration

func init() { laneRetirePoll.Store(int64(time.Second)) }

// laneStreamResetter is a stream open on a data lane that a retirement
// resets: a laneStream the server opened or a telemetry stream it accepted.
type laneStreamResetter interface{ Reset() error }

// laneRecord is what a session keeps about one of its data lanes beyond the
// yamux session: the non-tunnel streams open on it, without their kinds
// (yamux only knows stream ids). A recorded lane that is no longer the
// session's data lane takes no new stream: it is retired, or closing.
// Guarded by the session's dataMu.
type laneRecord struct {
	open map[laneStreamResetter]struct{}
}

// laneRecords maps each data lane of a session to its record.
type laneRecords map[*yamux.Session]*laneRecord

// recordLaneLocked starts the record of a lane being attached. Callers hold
// dataMu.
func (s *Session) recordLaneLocked(lane *yamux.Session) {
	if s.lanes == nil {
		s.lanes = laneRecords{}
	}
	if s.lanes[lane] == nil {
		s.lanes[lane] = &laneRecord{open: map[laneStreamResetter]struct{}{}}
	}
}

// forgetLane drops the record of a lane that has closed.
func (s *Session) forgetLane(lane *yamux.Session) {
	s.dataMu.Lock()
	delete(s.lanes, lane)
	s.dataMu.Unlock()
}

// noteLaneStream records a non-tunnel stream open on lane. For a session that
// retires its lanes it reports false when the lane is no longer the
// session's: the caller resets the stream. A session that does not keeps
// today's behaviour: the stream is kept, and fails as its closed lane does.
func (s *Session) noteLaneStream(lane *yamux.Session, stream laneStreamResetter) bool {
	s.dataMu.Lock()
	defer s.dataMu.Unlock()
	rec := s.lanes[lane]
	if rec == nil {
		return true // not a lane this session attached; it lives and dies with it
	}
	if s.data != lane && s.retiresLanes() {
		return false
	}
	rec.open[stream] = struct{}{}
	return true
}

// dropLaneStream forgets a stream that ended.
func (s *Session) dropLaneStream(lane *yamux.Session, stream laneStreamResetter) {
	s.dataMu.Lock()
	if rec := s.lanes[lane]; rec != nil {
		delete(rec.open, stream)
	}
	s.dataMu.Unlock()
}

// laneRetired reports whether lane is a lane of this session that is no
// longer its data lane: retired, or closing. Only a session that retires its
// lanes has any; for another the answer is always false, as before.
func (s *Session) laneRetired(lane *yamux.Session) bool {
	if !s.retiresLanes() {
		return false
	}
	s.dataMu.Lock()
	defer s.dataMu.Unlock()
	return s.lanes[lane] != nil && s.data != lane
}

// newLaneStream wraps a stream openStream opened on a data lane. A tunnel is
// not recorded: it is the one kind a retirement keeps. Any other kind opened
// on a lane retired meanwhile is reset and reported unavailable, as a lane
// gone before the open would be.
func (s *Session) newLaneStream(conn net.Conn, lane *yamux.Session, kind string) (net.Conn, error) {
	ls := &laneStream{Conn: conn, sess: s, ysess: lane, reset: make(chan struct{})}
	if kind == proto.StreamTunnel {
		return ls, nil
	}
	if !s.noteLaneStream(lane, ls) {
		_ = ls.Reset()
		return nil, fmt.Errorf("%w: node %s data lane retired or replaced while the stream opened", ErrDataLaneUnavailable, s.NodeUUID)
	}
	ls.tracked = true
	return ls, nil
}

// retiresLanes reports whether this session retires the data lanes it stops
// using instead of closing them.
func (s *Session) retiresLanes() bool { return s.HasCap(proto.CapDataLaneRetire) }

// closeRetiringData closes the session as Close does, except that its data
// lane is retired when the agent declared the capability. DropSessions runs
// it every observation while a session remains, so it is idempotent: only
// the caller that takes the lane off the session retires it.
func (s *Session) closeRetiringData(reason string) {
	if s.retiresLanes() {
		s.dataMu.Lock()
		lane := s.data
		if lane != nil {
			s.data = nil
			s.notifyDataChangeLocked()
		}
		s.dataMu.Unlock()
		if lane != nil {
			s.retireLane(lane, reason)
		}
	}
	s.Close()
}

// endReplacedLane ends a data lane attachData replaced: retired when the
// agent declared the capability, closed otherwise.
func (s *Session) endReplacedLane(old *yamux.Session) {
	s.endLane(old, retireLaneReplaced)
}

// endLaneOfEndedSession ends the data lane of a session whose ctrl connection
// ended while the lane was still its own. Close and closeRetiringData take the
// lane off before they end the session, so this only acts when the ctrl
// connection ended by itself: a relay moving to another member closes its end
// before this member's leader observation can run DropSessions, which then
// finds no session. The lane is the session's child and must not outlive it:
// an agent whose lane stays open keeps it bound to a session no member holds
// and never dials one the new session can take.
func (s *Session) endLaneOfEndedSession(lane *yamux.Session) {
	s.dataMu.Lock()
	current := s.data == lane
	if current {
		s.data = nil
		s.notifyDataChangeLocked()
	}
	s.dataMu.Unlock()
	if current {
		s.endLane(lane, retireSessionClosed)
	}
}

// endLane ends a lane its caller took off the session: retired when the agent
// declared the capability, closed otherwise.
func (s *Session) endLane(lane *yamux.Session, reason string) {
	if s.retiresLanes() {
		s.retireLane(lane, reason)
		return
	}
	_ = lane.Close()
}

// retireLane retires a lane its caller took off the session (see the file
// comment); each lane is taken off once, so it is retired once. The notice,
// the resets and the wait run on the lane's own goroutine, counted in the
// session work; callers may hold the hub's lock.
func (s *Session) retireLane(lane *yamux.Session, reason string) {
	if lane.IsClosed() {
		return
	}
	s.dataMu.Lock()
	s.recordLaneLocked(lane)
	rec := s.lanes[lane]
	open := make([]laneStreamResetter, 0, len(rec.open))
	for stream := range rec.open {
		open = append(open, stream)
	}
	rec.open = map[laneStreamResetter]struct{}{}
	s.dataMu.Unlock()
	tunnels := max(lane.NumStreams()-len(open), 0)
	// Counted like the session's other work, through begin rather than
	// trackSessionWork: DropSessions runs on the member's leader observation,
	// outside any counted parent. Once StopSessions has begun nothing is
	// kept, and the lane closes with the rest.
	ctx, done, ok := s.hub.sessionWork.begin()
	if !ok {
		_ = lane.Close()
		return
	}
	go func() {
		defer done()
		s.drainRetiredLane(ctx, lane, open, tunnels, reason)
	}()
}

// drainRetiredLane notifies the agent, resets the lane's non-tunnel streams,
// and closes the lane once it carries no stream. It returns when the lane
// closes, by itself or because the agent or the session work closed it.
func (s *Session) drainRetiredLane(sessions context.Context, lane *yamux.Session, open []laneStreamResetter, tunnels int, reason string) {
	defer s.forgetLane(lane)
	started := s.hub.now()
	ctx, cancel := context.WithTimeout(sessions, laneRetireNoticeTimeout)
	notice, _, err := writeStreamHeader(ctx, lane, proto.StreamHeader{Kind: proto.StreamLaneRetire})
	cancel()
	if err == nil {
		_ = notice.Close()
	}
	for _, stream := range open {
		_ = stream.Reset()
	}
	s.hub.log.Info("data lane retiring", "node", s.NodeUUID, "session_id", s.sessionID, "reason", reason, "tunnel_streams", tunnels)
	defer func() {
		s.hub.log.Info("data lane retired", "node", s.NodeUUID, "session_id", s.sessionID, "reason", reason, "tunnel_streams", tunnels, "duration", s.hub.now().Sub(started))
	}()
	ticker := time.NewTicker(time.Duration(laneRetirePoll.Load()))
	defer ticker.Stop()
	for {
		select {
		case <-lane.CloseChan():
			return
		case <-sessions.Done():
			// StopSessions: close the lane here rather than rely on the
			// lane's WebSocket being bound to the same context (ServeWS).
			_ = lane.Close()
			return
		case <-ticker.C:
		}
		if lane.NumStreams() == 0 {
			_ = lane.Close()
			return
		}
	}
}

// DropSessions closes every live agent session. Their agents dial again; a
// control-plane member that stopped leading uses it so they reach the leader.
// A session whose agent declared proto.CapDataLaneRetire has its data lane
// retired instead of closed, so inference streams on it run to their end.
func (h *Hub) DropSessions() {
	h.mu.RLock()
	sessions := make([]*Session, 0, len(h.sessions))
	for _, session := range h.sessions {
		sessions = append(sessions, session)
	}
	h.mu.RUnlock()
	for _, session := range sessions {
		session.closeRetiringData(retireLeaderChanged)
	}
}
