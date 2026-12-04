//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// A connection on the member route carries business forwarded to the leader,
// a relay's agent session and the agent data lanes forwarded byte for byte.
// Each end gives its TCP connections the liveness bound the database route
// already has (cluster.ConfigurePeerSocket): when the path stops carrying,
// the kernel closes them within cluster.PeerLivenessLimit, so a request in
// flight on one fails instead of waiting for its client to give up, and the
// leader's end of a relayed session or lane closes too (ADR 0110 decision
// 10). HTTP/2 PING is not an option: the route stays on HTTP/1.1, which can
// hand a connection over to an upgrade.
//
// The connections this member dialed to one member are also kept in a set,
// so the verdict that the route is down (member_forward_reach.go) closes all
// of them, the ones carrying a request included, for a path the kernel still
// takes for a live one.

// errMemberRouteDown is a dial refused while the route is judged down.
var errMemberRouteDown = errors.New("the member route to the leader is judged down")

type memberReachProbeKey struct{}

// withMemberReachProbe marks ctx as a probe of the route, which dials even
// while the route is judged down.
func withMemberReachProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, memberReachProbeKey{}, true)
}

func memberReachProbe(ctx context.Context) bool {
	probe, _ := ctx.Value(memberReachProbeKey{}).(bool)
	return probe
}

// memberRouteDialTimeout bounds the TCP connect and the TLS handshake of one
// dial on the member route.
const memberRouteDialTimeout = 5 * time.Second

// dialMemberRoute dials address over TCP with the peer liveness bound and
// completes the member route's TLS handshake.
func dialMemberRoute(ctx context.Context, config *tls.Config, address string) (*tls.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, memberRouteDialTimeout)
	defer cancel()
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	if err := cluster.ConfigurePeerSocket(raw); err != nil {
		_ = raw.Close()
		return nil, err
	}
	if config.ServerName == "" {
		// As tls.Dialer does: the certificate is checked against the host
		// dialed.
		config = config.Clone()
		if host, _, err := net.SplitHostPort(address); err == nil {
			config.ServerName = host
		}
	}
	conn := tls.Client(raw, config)
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return conn, nil
}

// memberRouteListener gives every connection it accepts the peer liveness
// bound. One that cannot take it is closed and the next one accepted.
type memberRouteListener struct {
	net.Listener
	log func(err error)
}

func (l memberRouteListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if err := cluster.ConfigurePeerSocket(conn); err != nil {
			_ = conn.Close()
			if l.log != nil {
				l.log(err)
			}
			continue
		}
		return conn, nil
	}
}

// memberRouteConns are the open connections this member dialed to one other
// member.
type memberRouteConns struct {
	mu    sync.Mutex
	conns map[*memberRouteConn]struct{}
}

// memberRouteConn is one of them; closing it takes it out of the set.
type memberRouteConn struct {
	*tls.Conn
	set  *memberRouteConns
	once sync.Once
}

func (c *memberRouteConn) Close() error {
	c.once.Do(func() {
		c.set.mu.Lock()
		delete(c.set.conns, c)
		c.set.mu.Unlock()
	})
	return c.Conn.Close()
}

// track adds conn to the set.
func (s *memberRouteConns) track(conn *tls.Conn) net.Conn {
	tracked := &memberRouteConn{Conn: conn, set: s}
	s.mu.Lock()
	if s.conns == nil {
		s.conns = map[*memberRouteConn]struct{}{}
	}
	s.conns[tracked] = struct{}{}
	s.mu.Unlock()
	return tracked
}

// closeAll closes every connection in the set and reports how many.
func (s *memberRouteConns) closeAll() int {
	s.mu.Lock()
	conns := make([]*memberRouteConn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	s.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
	return len(conns)
}
