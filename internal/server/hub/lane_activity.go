package hub

import (
	"context"
	"net"
	"sync/atomic"
)

// laneActivity is what a forwarded data lane's connection has moved. The
// leader's check of the current forwarded lane (watchRelayedLane) uses it
// (ADR 0110 decision 10.6): it judges the lane dead only when a ping goes
// unanswered for a whole timeout in which the lane moved nothing, counted
// from the ping or from the last sample that showed progress. On a cut
// path nothing arrives and nothing more is acknowledged. A busy lane whose
// pong comes late is not taken for a dead one:
//   - up, a transfer from the agent over a slow uplink keeps arriving while
//     the pong waits behind it in the agent's socket buffer: any byte read
//     counts;
//   - down, a push to an agent behind a slow downlink keeps draining through
//     the forwarding member while the ping waits behind it in the buffers on
//     the way, and the agent sends nothing back until it has consumed half a
//     window: the forwarding member's kernel acknowledging more than
//     laneAckedTransfer of it counts.
//
// Without that, every such transfer would be cut at every attempt.
type laneActivity struct {
	read atomic.Uint64
	// acked reads the bytes of the lane's connection the forwarding member's
	// kernel acknowledged; nil where it cannot be read (not Linux, not TCP).
	acked func() (uint64, bool)
}

// laneAckedTransfer is how much more the forwarding member's kernel must
// acknowledge since the ping, or since the lane last progressed, for the lane
// to count as carrying a push; the lane is judged dead when a ping timeout
// passes without that. The leader's own pings, keepalives and window updates on the lane
// come to well under 1 KiB in a timeout, and the forwarding member's kernel
// acknowledges them even when its relay is stuck or the agent's end is gone,
// so they must not count; 8 KiB keeps 8 times that margin. 8 KiB per 3 s is
// about 22 kbit/s: a push slower than that is judged on pings and reads
// alone, and is closed whenever its ping waits behind more than a timeout of
// it (ADR 0110 decision 10.6).
const laneAckedTransfer = 8 << 10

// laneProgress is one reading of laneActivity.
type laneProgress struct {
	read  uint64
	acked uint64
	known bool // acked was read
}

// load reads what the lane has moved so far; nil reports nothing ever.
func (a *laneActivity) load() laneProgress {
	if a == nil {
		return laneProgress{}
	}
	p := laneProgress{read: a.read.Load()}
	if a.acked != nil {
		p.acked, p.known = a.acked()
	}
	return p
}

// progressedSince reports whether the lane moved data since before, the
// reading at the ping or at the last progress: a byte read from the agent's
// side, or more than laneAckedTransfer acknowledged.
func (p laneProgress) progressedSince(before laneProgress) bool {
	if p.read != before.read {
		return true
	}
	return p.known && before.known && p.acked >= before.acked && p.acked-before.acked > laneAckedTransfer
}

// activityConn is a connection whose reads laneActivity counts.
type activityConn struct {
	net.Conn
	activity *laneActivity
}

func (c activityConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.activity.read.Add(uint64(n))
	}
	return n, err
}

type relayedConnKey struct{}

// WithRelayedConn records, on a connection the member route accepted, that
// connection, before any TLS or WebSocket wrapping: for a data lane the
// member route marked as relayed (WithRelayedSessionID), the leader's check
// reads its TCP state to tell a slow push from a cut path (ADR 0110 decision
// 10.6). Only the member route sets it, from its server's ConnContext.
func WithRelayedConn(ctx context.Context, conn net.Conn) context.Context {
	return context.WithValue(ctx, relayedConnKey{}, conn)
}

// relayedAcked is the acknowledged-bytes reader of the connection
// WithRelayedConn recorded, or nil: none recorded, not TCP underneath, or not
// Linux (tcpAckedOf).
func relayedAcked(ctx context.Context) func() (uint64, bool) {
	conn, _ := ctx.Value(relayedConnKey{}).(net.Conn)
	if conn == nil {
		return nil
	}
	return tcpAckedOf(conn)
}
