//go:build linux

package hub

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
)

// throttledConn reads at most chunk bytes every tick while running, and
// nothing while paused: an agent behind a slow downlink, or one whose
// forwarding member stopped taking the lane.
type throttledConn struct {
	net.Conn
	chunk  int
	tick   time.Duration
	paused *atomic.Bool
}

func (c throttledConn) Read(p []byte) (int, error) {
	for c.paused.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(c.tick)
	if len(p) > c.chunk {
		p = p[:c.chunk]
	}
	return c.Conn.Read(p)
}

// pushedLane is a forwarded current data lane on a real loopback TCP
// connection, read through the real acknowledged-bytes reader (tcpAckedOf),
// with real timers. The agent's end has a small receive buffer and reads
// through a throttle; the leader pushes on one stream for as long as the lane
// is open, so the buffers on the way fill and the leader's pings wait behind
// the push for far longer than the timeout: no pong comes while the test
// watches, and the agent sends back nothing but a window update after half a
// window (128 KiB, longer than the test at these rates).
type pushedLane struct {
	s        *Session
	lane     *yamux.Session
	activity *laneActivity
	paused   *atomic.Bool
}

// clock, when not nil, times the check instead of real timers.
func newPushedLane(t *testing.T, bytesPerSecond int, clock *livenessClock) *pushedLane {
	t.Helper()
	h := newTestHub(t)
	if clock != nil {
		h.livenessTimer = clock.after
	}
	ctrl, _ := yamuxPairData(t)
	pa, pb := net.Pipe()
	t.Cleanup(func() { _ = pa.Close(); _ = pb.Close() })
	go func() { _, _ = io.Copy(io.Discard, pb) }()
	s := newSession(h, ctrl, pa)
	s.NodeUUID, s.sessionID = "node-770", "sess-770"

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	small := func(_, _ string, raw syscall.RawConn) error {
		var setErr error
		if err := raw.Control(func(fd uintptr) {
			setErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096)
		}); err != nil {
			return err
		}
		return setErr
	}
	agentRaw, err := (&net.Dialer{Control: small}).Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = agentRaw.Close() })
	leaderRaw := <-accepted
	t.Cleanup(func() { _ = leaderRaw.Close() })

	acked := tcpAckedOf(leaderRaw)
	if acked == nil {
		t.Fatal("no reader for a TCP connection")
	}
	if _, ok := acked(); !ok {
		t.Fatal("TCP_INFO could not be read")
	}
	activity := &laneActivity{acked: acked}
	lane, err := yamux.Server(activityConn{Conn: leaderRaw, activity: activity}, laneYamuxConfig(proto.LaneData, io.Discard), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lane.Close() })

	paused := &atomic.Bool{}
	tick := 250 * time.Millisecond
	reader := throttledConn{Conn: agentRaw, chunk: bytesPerSecond / 4, tick: tick, paused: paused}
	agent, err := yamux.Client(reader, laneYamuxConfig(proto.LaneData, io.Discard), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = agent.Close() })
	// Runs before the close above: a paused reader never reaches the
	// connection's Read, so the agent's session could not shut down.
	t.Cleanup(func() { paused.Store(false) })
	go func() {
		for {
			stream, err := agent.AcceptStream()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, stream) }()
		}
	}()

	stream, err := lane.OpenStream(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		chunk := make([]byte, 32<<10)
		for {
			if _, err := stream.Write(chunk); err != nil {
				return
			}
		}
	}()
	time.Sleep(time.Second) // the buffers on the way fill
	s.attachDataVia(lane, laneVia{memberRoute: true, id: "lane-770", activity: activity})
	return &pushedLane{s: s, lane: lane, activity: activity, paused: paused}
}

// The leader's check of a forwarded current lane on a real connection, at
// push rates either side of laneAckedTransfer per timeout (8 KiB per 3 s,
// about 2.7 KiB/s): just above it (4 KiB/s) the lane stays open through
// several timeouts with its pongs stuck behind the push, then closes within
// a few timeouts once the agent's end stops reading (its kernel stops
// acknowledging, as on a cut path); just below it (2 KiB/s) the lane is closed
// as dead, the cost ADR 0110 decision 10.6 accepts for pushes that slow. The
// session goes on either way.
//
//	go test ./internal/server/hub -count=1 -run '^TestARelayedLaneOnARealConnectionIsJudgedByWhatItsPeerAcknowledges$'
func TestARelayedLaneOnARealConnectionIsJudgedByWhatItsPeerAcknowledges(t *testing.T) {
	timeout := time.Duration(livenessPingTimeout.Load())
	// The verdict comes at most a sample plus a timeout after the cut, or
	// after the check starts; the rest is the agent's receive buffer filling
	// after its reader stops, and the scheduler.
	bound := time.Duration(livenessPingInterval.Load()+livenessSampleInterval.Load()) + timeout + 2*time.Second

	t.Run("above the threshold", func(t *testing.T) {
		l := newPushedLane(t, 4<<10, nil)
		start := l.activity.load()
		time.Sleep(3 * timeout)
		if l.lane.IsClosed() {
			t.Fatal("a lane carrying a push above the threshold was closed for its late pongs")
		}
		now := l.activity.load()
		if now.read != start.read {
			t.Fatalf("the agent's end sent %d bytes; the test means the pongs to stay stuck", now.read-start.read)
		}
		if grew := now.acked - start.acked; grew <= 2*laneAckedTransfer {
			t.Fatalf("the peer's kernel acknowledged only %d bytes of a 4 KiB/s push in %s", grew, 3*timeout)
		}

		l.paused.Store(true)
		stopped := time.Now()
		waitFor(t, bound, l.lane.IsClosed, "the lane whose peer stopped receiving to close")
		t.Logf("closed %s after the peer stopped receiving", time.Since(stopped))
		if got := l.s.endedFor(); got != "" {
			t.Fatalf("the session ended as %q; only its lane is dead", got)
		}
	})

	t.Run("below the threshold", func(t *testing.T) {
		l := newPushedLane(t, 2<<10, nil)
		started := time.Now()
		waitFor(t, bound, l.lane.IsClosed, "the lane with a push below the threshold to close")
		t.Logf("closed %s after the check started", time.Since(started))
		if got := l.s.endedFor(); got != "" {
			t.Fatalf("the session ended as %q; only its lane is dead", got)
		}
	})
}

// A busy lane cut while a ping is outstanding: the push drained after the
// ping was sent, then the path was cut. Progress since the ping must not buy
// the lane another whole timeout counted from the ping's deadline: the check
// samples the lane every livenessSampleInterval, the first sample after the
// cut sees that progress, and the lane is judged dead a timeout after it, at
// most a sample plus a timeout after the cut (ADR 0110 decision 10.6). The
// connection, its buffers and its acknowledged-bytes reader are real; the
// check's timers are the test's, so the cut can fall inside the ping, and
// the time to the verdict is what the fired timers stand for, counted from
// the ping's first one (the cut falls inside it).
//
//	go test ./internal/server/hub -count=1 -run '^TestABusyLaneCutDuringAPingIsJudgedATimeoutAfterTheCut$'
func TestABusyLaneCutDuringAPingIsJudgedATimeoutAfterTheCut(t *testing.T) {
	clock := newLivenessClock()
	l := newPushedLane(t, 8<<10, clock)
	ofLane := func(k *livenessTick) bool { return k.s == l.s && k.checked == l.lane && k.check == checkCurrentLane }
	clock.await(t, ofLane, "the first ping").fire()
	pending := clock.await(t, ofLane, "the outstanding ping's first timer")
	atPing := l.activity.load()

	// The push drains past the threshold while the ping is outstanding.
	waitFor(t, 10*time.Second, func() bool {
		return l.activity.load().acked-atPing.acked > 2*laneAckedTransfer
	}, "the push to drain past the threshold after the ping")
	// The cut: the agent's end stops reading; once its receive buffer is
	// full its kernel acknowledges nothing more.
	l.paused.Store(true)
	settled := l.activity.load().acked
	for {
		time.Sleep(300 * time.Millisecond)
		now := l.activity.load().acked
		if now == settled {
			break
		}
		settled = now
	}
	if now := l.activity.load(); now.read != atPing.read {
		t.Fatalf("the agent's end sent %d bytes; the test means the pong to stay stuck", now.read-atPing.read)
	}

	// A sample is no longer than the wait between pings, so the bound is
	// the one a cut between pings has: interval plus timeout. Without the
	// sampling the progress since the ping buys a whole second timeout.
	limit := time.Duration(livenessPingInterval.Load() + livenessPingTimeout.Load())
	var after time.Duration
	for pending != nil {
		after += pending.d
		if after > limit {
			t.Fatalf("the lane is still open %s after the cut, want closed within %s (a ping interval plus a timeout)", after, limit)
		}
		fired := pending
		fired.fire()
		pending = nextTimerOrClose(t, clock, func(k *livenessTick) bool { return ofLane(k) && k != fired }, l.lane.IsClosed)
	}
	if after < time.Duration(livenessPingTimeout.Load()) {
		t.Fatalf("the lane closed %s after the cut, before a whole timeout without progress", after)
	}
	t.Logf("closed %s (timer time) after the cut", after)
	if got := l.s.endedFor(); got != "" {
		t.Fatalf("the session ended as %q; only its lane is dead", got)
	}
}

// nextTimerOrClose returns the next pending timer match accepts, or nil once
// closed reports true.
func nextTimerOrClose(t *testing.T, clock *livenessClock, match func(*livenessTick) bool, closed func() bool) *livenessTick {
	t.Helper()
	deadline := time.Now().Add(sessionEndWait)
	for time.Now().Before(deadline) {
		clock.mu.Lock()
		for _, p := range clock.pending {
			if match(p) {
				clock.mu.Unlock()
				return p
			}
		}
		clock.mu.Unlock()
		if closed() {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("neither another timer nor the lane closed")
	return nil
}
