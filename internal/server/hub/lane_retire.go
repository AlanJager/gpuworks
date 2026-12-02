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
// Three moments retire a lane: this member stops leading the database
// (DropSessions), a new ctrl session replaces the node's session (register),
// and a new data lane replaces the session's lane (attachData). A session
// whose agent did not declare the capability keeps closing its lane there.
// The lane's WebSocket stays bound to the session work (ServeWS), and
// serveDataLane keeps waiting on its CloseChan, so StopSessions and process
// exit still close a retired lane.

// Reasons a lane retires, as logged.
const (
	retireLeaderChanged   = "leader_changed"
	retireSessionReplaced = "session_replaced"
	retireLaneReplaced    = "lane_replaced"
)

// laneRetireNoticeTimeout bounds opening the lane.retire stream. A lane that
// cannot take one within it is not healthy; it is still retired and ends
// when its keepalive fails or its streams do.
const laneRetireNoticeTimeout = 10 * time.Second

// laneRetirePoll is how often a retired lane is checked for open streams; a
// test shortens it.
var laneRetirePoll atomic.Int64 // time.Duration

func init() { laneRetirePoll.Store(int64(time.Second)) }

// laneStreamResetter is a stream open on a data lane that a retirement
// resets: a laneStream the server opened or a telemetry stream it accepted.
type laneStreamResetter interface{ Reset() error }

// laneRecord is what a session keeps about one of its data lanes beyond the
// yamux session: the non-tunnel streams open on it (without their kinds;
// yamux only knows stream ids) and whether it is retired. Guarded by the
// session's dataMu.
type laneRecord struct {
	open    map[laneStreamResetter]struct{}
	retired bool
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

// noteLaneStream records a non-tunnel stream open on lane. It reports false
// when the lane is already retired: the caller resets the stream instead.
func (s *Session) noteLaneStream(lane *yamux.Session, stream laneStreamResetter) bool {
	s.dataMu.Lock()
	defer s.dataMu.Unlock()
	rec := s.lanes[lane]
	if rec == nil {
		return true // not a lane this session attached; it lives and dies with it
	}
	if rec.retired {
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

// laneRetired reports whether lane is a retired lane of this session.
func (s *Session) laneRetired(lane *yamux.Session) bool {
	s.dataMu.Lock()
	defer s.dataMu.Unlock()
	rec := s.lanes[lane]
	return rec != nil && rec.retired
}

// newLaneStream wraps a stream openStream opened on a data lane. A tunnel is
// not recorded: it is the one kind a retirement keeps. Any other kind opened
// on a lane retired meanwhile is reset and reported unavailable, as a lane
// gone before the open would be.
func (s *Session) newLaneStream(conn net.Conn, lane *yamux.Session, kind string) (net.Conn, error) {
	ls := &laneStream{Conn: conn, sess: s, ysess: lane}
	if kind == proto.StreamTunnel {
		return ls, nil
	}
	if !s.noteLaneStream(lane, ls) {
		_ = ls.Reset()
		return nil, fmt.Errorf("%w: node %s data lane retired while the stream opened", ErrDataLaneUnavailable, s.NodeUUID)
	}
	ls.tracked = true
	return ls, nil
}

// retiresLanes reports whether this session retires the data lanes it stops
// using instead of closing them.
func (s *Session) retiresLanes() bool { return s.HasCap(proto.CapDataLaneRetire) }

// closeRetiringData closes the session as Close does, except that its data
// lane is retired when the agent declared the capability. DropSessions runs
// it every observation while a session remains, so it is idempotent: a lane
// already taken off is not retired twice.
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
	if s.retiresLanes() {
		s.retireLane(old, retireLaneReplaced)
		return
	}
	_ = old.Close()
}

// retireLane retires a lane already taken off the session (see the file
// comment). The notice, the resets and the wait run on the lane's own
// goroutine; callers may hold the hub's lock.
func (s *Session) retireLane(lane *yamux.Session, reason string) {
	if lane.IsClosed() {
		return
	}
	s.dataMu.Lock()
	s.recordLaneLocked(lane)
	rec := s.lanes[lane]
	if rec.retired {
		s.dataMu.Unlock()
		return
	}
	rec.retired = true
	open := make([]laneStreamResetter, 0, len(rec.open))
	for stream := range rec.open {
		open = append(open, stream)
	}
	rec.open = map[laneStreamResetter]struct{}{}
	s.dataMu.Unlock()
	tunnels := max(lane.NumStreams()-len(open), 0)
	go s.drainRetiredLane(lane, open, tunnels, reason)
}

// drainRetiredLane notifies the agent, resets the lane's non-tunnel streams,
// and closes the lane once it carries no stream. It returns when the lane
// closes, by itself or because the agent or the session work closed it.
func (s *Session) drainRetiredLane(lane *yamux.Session, open []laneStreamResetter, tunnels int, reason string) {
	defer s.forgetLane(lane)
	started := s.hub.now()
	ctx, cancel := context.WithTimeout(context.Background(), laneRetireNoticeTimeout)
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
