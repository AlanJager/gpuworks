package hub

import (
	"sync/atomic"
	"time"

	"github.com/libp2p/go-yamux/v5"
)

// A session another member relays reaches the leader over that member's
// member-route connection: the relay (agent_relay.go) terminates the agent's
// connection and runs a yamux of its own to the leader. When that connection
// stops carrying, nothing else on the leader notices before the yamux
// keepalive gives up (yamux.go: a ping every 10 s, 30 s for its answer), and
// until then streams keep opening on the session's lanes and hang (ADR 0110
// decision 10, GWKS-708). So the leader pings the session's own yamux, which
// the relay answers, and ends the session as relay_lost when a ping goes
// unanswered: at most livenessPingInterval plus livenessPingTimeout after the
// last answer, the same order as the entry member's own verdict on its route
// (ADR 0106).
//
// A retiring data lane another member forwards is pinged the same way and
// closed when it stops answering (lane_retire.go): the tunnels it is kept for
// cannot finish on a dead path, and a retirement has no time limit otherwise
// (ADR 0096). Neither check runs on a connection that reached the leader
// directly: its pings cross the agent's own network, where 3 s without an
// answer is a slow uplink as often as a dead one, and the yamux keepalive
// stays its judge.
//
// Neither value is stretched by the storage tier: no storage is on the path.

// livenessPingInterval is the wait between one answered ping and the next,
// and livenessPingTimeout how long a ping may go unanswered. A test lengthens
// the timeout, so a slow scheduler does not pass for a dead path.
var (
	livenessPingInterval atomic.Int64 // time.Duration
	livenessPingTimeout  atomic.Int64 // time.Duration
)

func init() {
	livenessPingInterval.Store(int64(time.Second))
	livenessPingTimeout.Store(int64(3 * time.Second))
}

// livenessTimer is a timer of a liveness check: the channel it fires on and a
// stop. A Hub's livenessTimer, set only by tests, makes them instead of the
// runtime; it is told which session and which of its yamux sessions is being
// checked.
type livenessTimer func(s *Session, checked *yamux.Session, d time.Duration) (<-chan time.Time, func() bool)

func (s *Session) livenessAfter(checked *yamux.Session, d time.Duration) (<-chan time.Time, func() bool) {
	if s.hub != nil && s.hub.livenessTimer != nil {
		return s.hub.livenessTimer(s, checked, d)
	}
	t := time.NewTimer(d)
	return t.C, t.Stop
}

// awaitSilence pings checked, one ping livenessPingInterval after the last
// was answered, and returns true once one is not answered within
// livenessPingTimeout. It returns false when stop closes or checked shuts
// down first: whatever ended it decides what follows.
//
// A ping still unanswered when it returns true goes on in its own goroutine
// until checked shuts down, which the caller then does.
func (s *Session) awaitSilence(checked *yamux.Session, stop <-chan struct{}) bool {
	for {
		wait, cancel := s.livenessAfter(checked, time.Duration(livenessPingInterval.Load()))
		select {
		case <-stop:
			cancel()
			return false
		case <-checked.CloseChan():
			cancel()
			return false
		case <-wait:
		}
		answered := make(chan error, 1)
		go func() {
			_, err := checked.Ping()
			answered <- err
		}()
		deadline, cancel := s.livenessAfter(checked, time.Duration(livenessPingTimeout.Load()))
		select {
		case <-stop:
			cancel()
			return false
		case err := <-answered:
			cancel()
			if err != nil {
				// Shut down, or go-yamux's own ping timeout ran out first
				// (a timer a test holds back): only the latter is silence.
				return !checked.IsClosed()
			}
		case <-deadline:
			return true
		}
	}
}

// watchRelay ends a relayed session whose member-route connection stopped
// answering, as relay_lost; it returns when the session ends for any reason.
// ServeWS runs it, counted in the session work, for a connection the member
// route marked as relayed.
func (s *Session) watchRelay() {
	if s.awaitSilence(s.ysess, s.closed) {
		s.endLostRelay()
	}
}

// endLostRelay ends the session as relay_lost: its current data lane is
// closed, not retired, so the tunnels on it fail at once with the retryable
// ErrDataLaneUnavailable, and opens wait for the node's next session (End,
// endPolicies).
func (s *Session) endLostRelay() {
	s.hub.log.Warn("relayed agent session stopped answering on the member route; ending it",
		"node", s.NodeUUID, "session_id", s.sessionID, "remote", s.remote,
		"unanswered_for", time.Duration(livenessPingTimeout.Load()))
	s.End(endRelayLost)
}
