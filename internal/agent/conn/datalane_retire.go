package conn

import (
	"errors"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
)

// A data lane this agent stops using is retired rather than closed (ADR
// 0096): it keeps serving the streams on it, accepts the streams the server
// had already set out to open, and closes once none is left. Two things
// retire a lane: a lane.retire stream the server opens on it, and the ctrl
// connection it belongs to ending (the agent reconnecting by itself). The
// retiring lanes belong to the agent process, not to one connection: the
// agent makes a new Conn per reconnect.

const (
	// maxRetiringLanes bounds the lanes kept retiring at once; a fifth one
	// closes the oldest. Each is a data-profile yamux session with windows
	// of up to 16 MiB, so the bound keeps the worst case's memory bounded.
	maxRetiringLanes = 4
	// retireRedialJitter bounds the random wait before dialing the lane that
	// replaces one the server retired, the same order as the ctrl lane's
	// fast reconnect jitter (internal/agent/app).
	retireRedialJitter = 250 * time.Millisecond
	// After a retirement the redial retries a 503 or a stale_session every
	// retireFastRetryBase plus up to retireFastRetryJitter, for about
	// retireFastRetryWindow (the freshness of a member's view of the
	// leader), then falls back to the usual backoff.
	retireFastRetryBase   = 200 * time.Millisecond
	retireFastRetryJitter = 200 * time.Millisecond
	retireFastRetryWindow = 3 * time.Second
	// retiringLanePoll is how often a retiring lane is checked for streams.
	retiringLanePoll = time.Second
)

// errDataLaneRetired ends a data lane attempt whose lane the server retired:
// the lane goes on serving as a retiring lane while a new one is dialed.
var errDataLaneRetired = errors.New("data lane retired by the server")

func retireRedialDelay() time.Duration {
	return time.Duration(rand.Int64N(int64(retireRedialJitter)))
}

func retireFastRetryDelay() time.Duration {
	return retireFastRetryBase + time.Duration(rand.Int64N(int64(retireFastRetryJitter)))
}

// retireRetryable reports whether a failed redial is one a cluster settling
// on its leader answers: a 503 from a member (not_the_leader,
// no_known_leader) or a stale_session from a leader whose session wait ended.
// The two 503 reasons are not told apart.
func retireRetryable(err error) bool {
	var rej *RejectError
	if errors.As(err, &rej) && rej.Reason == proto.RejectStaleSession {
		return true
	}
	var dial *dataLaneDialError
	return errors.As(err, &dial) && dial.status == 503
}

// RetiringLanes holds an agent process's retiring data lanes. The agent
// creates one and hands it to every connection (Conn.SetRetiringLanes);
// Close ends them all when the process stops.
type RetiringLanes struct {
	log  *slog.Logger
	poll time.Duration // zero means retiringLanePoll; tests shorten it

	mu     sync.Mutex
	lanes  []*yamux.Session // oldest first
	closed bool
}

// NewRetiringLanes returns an empty set.
func NewRetiringLanes(log *slog.Logger) *RetiringLanes {
	if log == nil {
		log = slog.Default()
	}
	return &RetiringLanes{log: log}
}

// add starts retiring lane; adding a lane already retiring does nothing.
func (r *RetiringLanes) add(lane *yamux.Session) {
	if lane.IsClosed() {
		return // nothing left to keep; it must not take a live lane's place
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = lane.Close()
		return
	}
	if slices.Contains(r.lanes, lane) {
		r.mu.Unlock()
		return
	}
	var oldest *yamux.Session
	if len(r.lanes) >= maxRetiringLanes {
		oldest = r.lanes[0]
		r.lanes = slices.Delete(r.lanes, 0, 1)
	}
	r.lanes = append(r.lanes, lane)
	r.mu.Unlock()
	if oldest != nil {
		r.log.Warn("too many retiring data lanes; closing the oldest, which ends its streams", "limit", maxRetiringLanes, "streams", oldest.NumStreams())
		_ = oldest.Close()
	}
	go r.drain(lane)
}

// drain closes lane once it carries no stream, and forgets it once closed.
func (r *RetiringLanes) drain(lane *yamux.Session) {
	defer r.remove(lane)
	poll := r.poll
	if poll <= 0 {
		poll = retiringLanePoll
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		if lane.NumStreams() == 0 {
			_ = lane.Close()
			return
		}
		select {
		case <-lane.CloseChan():
			return
		case <-ticker.C:
		}
	}
}

func (r *RetiringLanes) remove(lane *yamux.Session) {
	r.mu.Lock()
	if i := slices.Index(r.lanes, lane); i >= 0 {
		r.lanes = slices.Delete(r.lanes, i, i+1)
	}
	r.mu.Unlock()
}

// count reports how many lanes are retiring.
func (r *RetiringLanes) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.lanes)
}

// Close closes every retiring lane, and any lane added later at once.
func (r *RetiringLanes) Close() {
	r.mu.Lock()
	r.closed = true
	lanes := r.lanes
	r.lanes = nil
	r.mu.Unlock()
	for _, lane := range lanes {
		_ = lane.Close()
	}
}

// laneRetirement is one connection's part in retiring lanes: the process'
// set, and the notice that wakes the attempt serving the current data lane
// (c.dataSess), which a lane.retire stream on that lane closes.
type laneRetirement struct {
	mu     sync.Mutex
	set    *RetiringLanes
	notice chan struct{}
}

// SetRetiringLanes makes the connection keep the lanes it retires in r,
// which outlives it. Call before Run. Without it a connection keeps them in
// a set of its own, which nothing closes before their streams end.
func (c *Conn) SetRetiringLanes(r *RetiringLanes) {
	c.lanes.mu.Lock()
	c.lanes.set = r
	c.lanes.mu.Unlock()
}

func (c *Conn) retiringLanes() *RetiringLanes {
	c.lanes.mu.Lock()
	defer c.lanes.mu.Unlock()
	if c.lanes.set == nil {
		c.lanes.set = NewRetiringLanes(c.log)
	}
	return c.lanes.set
}

// watchLaneRetire returns a channel closed when a lane.retire notice retires
// the lane the calling attempt is about to make current.
func (c *Conn) watchLaneRetire() <-chan struct{} {
	c.lanes.mu.Lock()
	defer c.lanes.mu.Unlock()
	c.lanes.notice = make(chan struct{})
	return c.lanes.notice
}

// handleLaneRetire serves a lane.retire stream: the lane it arrived on
// retires. When it is the current lane, the attempt serving it returns and
// a new lane is dialed; when the agent already left it, it only retires.
// The stream closes last, so the lane carries it until the attempt has been
// told: an attempt never sees a lane with no stream close before the notice.
func (c *Conn) handleLaneRetire(stream *yamux.Stream) {
	defer stream.Close()
	lane := stream.Session()
	if lane == nil || lane == c.ysess {
		return // the ctrl lane does not retire
	}
	if c.retireDataLane(lane, true) {
		c.log.Info("the server retired the data lane; dialing a new one")
	}
}

// retireDataLane moves lane into the retiring set. When it was the current
// lane it stops being current, notify wakes the attempt serving it, and its
// telemetry streams close (their batches go again on the next lane); it
// reports whether it was current.
func (c *Conn) retireDataLane(lane *yamux.Session, notify bool) bool {
	c.dataMu.Lock()
	current := c.dataSess == lane
	if current {
		c.dataSess = nil
	}
	c.dataMu.Unlock()
	if current && notify {
		c.lanes.mu.Lock()
		if c.lanes.notice != nil {
			close(c.lanes.notice)
			c.lanes.notice = nil
		}
		c.lanes.mu.Unlock()
	}
	if current {
		c.closeTelemetryOn(lane)
	}
	c.retiringLanes().add(lane)
	return current
}

// endDataLane ends the connection's hold on its data lane when the ctrl
// connection ends: an agent_dial connection retires it, server_dial closes it
// as its parent's child.
func (c *Conn) endDataLane(retire bool) {
	if !retire {
		c.closeDataLane()
		return
	}
	c.dataMu.Lock()
	lane := c.dataSess
	c.dataMu.Unlock()
	if lane != nil {
		c.retireDataLane(lane, false)
	}
}

// closeTelemetryOn closes the telemetry streams open on lane without waiting
// for their locks: a write blocked on the lane holds one, and closing its
// stream is what releases it.
func (c *Conn) closeTelemetryOn(lane *yamux.Session) {
	for _, ts := range []*telemetryStream{&c.tel.metrics, &c.tel.logs} {
		if stream := ts.live.Load(); stream != nil && stream.Session() == lane {
			_ = stream.Close()
		}
	}
}
