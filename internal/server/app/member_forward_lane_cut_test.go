//go:build linux && dqlite

package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The member-route cut of GWKS-770 (soak S02), through the real components:
// three members, member 1 leading; each member serves a hub of its own over
// one store and routes agents as in production (memberAgentRelay for the
// control connection, proxyTo for the data lane, over the mutual-TLS member
// route). The entry in front of them hands the agent's control connection to
// member 3 and its data lane to member 2 (it places each connection on its
// own). Then member 2's route to the leader is cut: its packets dropped in
// both directions, as by a firewall.
//
// The session's own path, through member 3, carries, so nothing ends it. The
// data lane, through member 2, carries every inference stream to the node.
// The leader pings that lane itself, closes it within its 4 s bound and tells
// the agent over the control connection, and the agent's next lane (placed by
// the entry on member 3) serves the requests on the leader again: a stream in
// flight on the cut lane fails with the retryable data-lane error instead of
// hanging until member 2's own verdict, and a request sent after the verdict
// is answered. Member 2's verdict on its route is not waited for: its probes
// are disabled here, so nothing on member 2 ever closes the forwarded lane.
//
//	make test-dqlite-engine DQLITE_ENGINE_PKGS=./internal/server/app GO_TEST_FLAGS='-run ^TestACutMemberRouteStallsOnlyTheDataLanesItForwards$'
func TestACutMemberRouteStallsOnlyTheDataLanesItForwards(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, fmt.Sprintf("member_lane_cut_%d", retireStoreSeq.Add(1))), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	hubs := map[uint64]*hub.Hub{}
	for _, id := range []uint64{1, 2, 3} {
		hubs[id] = hub.New(st, slog.Default())
	}
	c := newForwardClusterWith(t, func(m *forwardMember) {
		h := hubs[m.id]
		m.agentConnect = http.HandlerFunc(h.ServeWS)
		m.forward.sessions, m.forward.drop = h.SessionCount, h.DropSessions
		m.forward.agents = newMemberAgentRelay(m.forward, h)
		// No verdict on member 2's route: what recovers the node must be
		// the leader's own check, not member 2 closing its connections.
		m.forward.withoutReach = true
	}, 1, 2, 3)
	t.Cleanup(func() {
		for _, h := range hubs {
			h.StopSessions()
		}
	})
	cut := newCutProxy(t, c.members[1].route.Addr().String())
	c.members[2].forward.SetMemberRoute(1, cut.addr())
	c.lead(1)

	// The entry: control connections to member 3, data lanes to dataTo.
	proxyTo := func(m *forwardMember) *httputil.ReverseProxy {
		target, err := url.Parse(m.public.URL)
		if err != nil {
			t.Fatal(err)
		}
		return httputil.NewSingleHostReverseProxy(target)
	}
	ctrlTo := proxyTo(c.members[3])
	var dataTo atomic.Pointer[httputil.ReverseProxy]
	dataTo.Store(proxyTo(c.members[2]))
	entry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("lane") == "data" {
			dataTo.Load().ServeHTTP(w, r)
			return
		}
		ctrlTo.ServeHTTP(w, r)
	}))
	t.Cleanup(entry.Close)

	node, token, err := st.CreateNodePending("lane-cut")
	if err != nil {
		t.Fatal(err)
	}
	set := agentconn.NewRetiringLanes(slog.Default())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			a := agentconn.New(agentconn.Credentials{ServerURL: entry.URL, NodeUUID: node.UUID, NodeToken: token, DataLane: true}, nil, nil, gpu.NoAccelerator{}, slog.Default())
			a.SetRetiringLanes(set)
			_ = a.Run(ctx)
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done; set.Close() })
	leader := hubs[1]
	deadline := time.Now().Add(15 * time.Second)
	for leader.DataLaneState(node.UUID) != "attached" {
		if time.Now().After(deadline) {
			t.Fatalf("no data lane on the leader (state %s)", leader.DataLaneState(node.UUID))
		}
		time.Sleep(20 * time.Millisecond)
	}
	registered := leader.SessionCount()

	engine, release := retireEngine(t)
	open := func(within time.Duration) (net.Conn, *bufio.Reader, error) {
		ctx, cancel := context.WithTimeout(context.Background(), within)
		defer cancel()
		conn, err := leader.OpenTunnel(ctx, node.UUID, engine)
		if err != nil {
			return nil, nil, err
		}
		if _, err := io.WriteString(conn, "request\n"); err != nil {
			return nil, nil, err
		}
		r := bufio.NewReader(conn)
		_ = conn.SetReadDeadline(time.Now().Add(within))
		if line, err := r.ReadString('\n'); err != nil || line != "part1\n" {
			_ = conn.Close()
			return nil, nil, fmt.Errorf("first part = %q, %w", line, err)
		}
		return conn, r, nil
	}
	inFlight, inFlightIn, err := open(10 * time.Second)
	if err != nil {
		t.Fatalf("a request before the cut: %v", err)
	}

	cut.setCut(true)
	cutAt := time.Now()
	// The entry now places the agent's next data lane on member 3.
	dataTo.Store(proxyTo(c.members[3]))

	// The stream in flight on the cut lane fails with the retryable error
	// once the leader's check closes the lane: at most its 4 s bound after
	// the last answer, with room for a loaded machine, and well before
	// anything on member 2 or the yamux keepalive (10 s + 30 s) would.
	const bound = 4 * time.Second
	const slack = 4 * time.Second
	_ = inFlight.SetReadDeadline(cutAt.Add(bound + slack))
	if line, err := inFlightIn.ReadString('\n'); err == nil {
		t.Fatalf("the stream on the cut lane answered %q", line)
	} else if !errors.Is(err, hub.ErrDataLaneUnavailable) {
		t.Fatalf("the stream on the cut lane failed with %v after %s, want ErrDataLaneUnavailable within %s", err, time.Since(cutAt).Round(time.Millisecond), bound+slack)
	}
	failedAfter := time.Since(cutAt)

	// A request after the verdict is answered on the agent's next lane,
	// within the reattach wait.
	next, nextIn, err := open(10 * time.Second)
	if err != nil {
		t.Fatalf("a request after the leader closed the cut lane: %v", err)
	}
	recovered := time.Since(cutAt)
	t.Logf("cut lane failed after %s; a request was answered again %s after the cut", failedAfter.Round(time.Millisecond), recovered.Round(time.Millisecond))
	if recovered > bound+slack+5*time.Second {
		t.Fatalf("requests on the leader recovered %s after the cut", recovered)
	}
	close(release)
	_ = next.SetReadDeadline(time.Now().Add(10 * time.Second))
	if line, err := nextIn.ReadString('\n'); err != nil || line != "part2\n" {
		t.Fatalf("second part after recovery = %q, %v", line, err)
	}
	_ = next.Close()
	_ = inFlight.Close()

	// The session went on: only its lane was replaced.
	if !leader.Online(node.UUID) || leader.SessionCount() != registered {
		t.Fatalf("the agent's session on the leader did not go on (online %t, sessions %d, were %d)", leader.Online(node.UUID), leader.SessionCount(), registered)
	}
	if n := leader.CtrlDataPlaneStreamCount(node.UUID); n != 0 {
		t.Fatalf("the leader carried %d data-plane streams on ctrl", n)
	}
}
