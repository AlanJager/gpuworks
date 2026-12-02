//go:build linux && dqlite

package app

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	yamux "github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/wsconn"
)

// cutProxy relays TCP to a member's route until it is cut. Cut, it drops
// what it reads in both directions and leaves every connection open, as a
// firewall that drops a port's packets does: nothing is refused, nothing
// arrives. Connections accepted while cut stay silent too; once restored, new
// connections relay again and the silenced ones stay silent.
type cutProxy struct {
	ln     net.Listener
	target string
	cut    atomic.Bool
	// refuseNew closes every connection accepted from now on at once and
	// leaves the open ones relaying, as a peer that stopped accepting does.
	refuseNew atomic.Bool
	mu        sync.Mutex
	conns     []*cutConn
}

type cutConn struct {
	dead       atomic.Bool
	client, up net.Conn
}

func newCutProxy(t *testing.T, target string) *cutProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &cutProxy{ln: ln, target: target}
	go p.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, c := range p.conns {
			_ = c.client.Close()
			if c.up != nil {
				_ = c.up.Close()
			}
		}
	})
	return p
}

func (p *cutProxy) addr() string { return p.ln.Addr().String() }

func (p *cutProxy) serve() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		if p.refuseNew.Load() {
			_ = client.Close()
			continue
		}
		c := &cutConn{client: client}
		c.dead.Store(p.cut.Load())
		p.mu.Lock()
		p.conns = append(p.conns, c)
		p.mu.Unlock()
		if c.dead.Load() {
			continue
		}
		up, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		p.mu.Lock()
		c.up = up
		p.mu.Unlock()
		go c.pipe(up, client)
		go c.pipe(client, up)
	}
}

func (c *cutConn) pipe(dst, src net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 && !c.dead.Load() {
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			if !c.dead.Load() {
				_ = dst.Close()
			}
			return
		}
	}
}

func (p *cutProxy) setCut(cut bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cut.Store(cut)
	if cut {
		for _, c := range p.conns {
			c.dead.Store(true)
		}
	}
}

// readyz is a member's answer to the readiness probe, and the refusal code.
func readyz(t *testing.T, m *forwardMember) (int, string) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(m.public.URL + "/api/v1/readyz")
	if err != nil {
		t.Fatalf("readyz on member %d did not answer: %v", m.id, err)
	}
	resp.Body.Close()
	return resp.StatusCode, resp.Header.Get(businessRefusalHeader)
}

func waitReadyz(t *testing.T, m *forwardMember, status int, reason string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		got, refusal := readyz(t, m)
		if got == status && refusal == reason {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("member %d readyz = %d %q after %s; want %d %q", m.id, got, refusal, within, status, reason)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A follower whose route to the leader is cut (its packets dropped, as by a
// firewall) stops saying it is ready, with the code leader_unreachable, and
// refuses business at once instead of letting it hang. The leader and the
// other follower stay ready. Once the route carries again, so does the
// follower.
func TestFollowerReadinessFollowsItsRouteToTheLeader(t *testing.T) {
	c := newForwardCluster(t, 1, 2, 3)
	proxy := newCutProxy(t, c.members[1].route.Addr().String())
	c.members[3].forward.SetMemberRoute(1, proxy.addr())
	c.lead(1)
	follower := c.members[3]
	waitReadyz(t, follower, http.StatusOK, "", 5*time.Second)
	if status, body, _ := forwardGet(t, follower.public.URL+"/api/v1/nodes"); status != http.StatusOK || !strings.HasPrefix(body, "member=1 ") {
		t.Fatalf("business through the follower before the cut = %d %q", status, body)
	}

	proxy.setCut(true)
	waitReadyz(t, follower, http.StatusServiceUnavailable, refusalLeaderUnreachable, 20*time.Second)
	for _, id := range []uint64{1, 2} {
		if status, refusal := readyz(t, c.members[id]); status != http.StatusOK {
			t.Fatalf("member %d readyz = %d %q while only member 3's route is cut", id, status, refusal)
		}
	}
	client := &http.Client{Timeout: 2 * time.Second}
	started := time.Now()
	resp, err := client.Get(follower.public.URL + "/api/v1/nodes")
	if err != nil {
		t.Fatalf("business through the cut follower hung: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(businessRefusalHeader) != refusalLeaderUnreachable {
		t.Fatalf("business through the cut follower = %d %q", resp.StatusCode, resp.Header.Get(businessRefusalHeader))
	}
	if took := time.Since(started); took > time.Second {
		t.Fatalf("the refusal took %s; want it at once", took)
	}

	proxy.setCut(false)
	waitReadyz(t, follower, http.StatusOK, "", 20*time.Second)
	if status, body, _ := forwardGet(t, follower.public.URL+"/api/v1/nodes"); status != http.StatusOK || !strings.HasPrefix(body, "member=1 ") {
		t.Fatalf("business through the follower after the route came back = %d %q", status, body)
	}
}

// During an election every member is without a known leader. Readiness does
// not drop for that: an entry layer would otherwise take the whole pool out
// for every election. Business is refused at once with no_known_leader, as
// before.
func TestNoKnownLeaderLeavesReadinessAlone(t *testing.T) {
	c := newForwardCluster(t, 1, 2, 3)
	for _, m := range c.members {
		if status, refusal := readyz(t, m); status != http.StatusOK {
			t.Fatalf("member %d readyz without a known leader = %d %q", m.id, status, refusal)
		}
		if status, _, header := forwardGet(t, m.public.URL+"/api/v1/nodes"); status != http.StatusServiceUnavailable || header.Get(businessRefusalHeader) != refusalNoKnownLeader {
			t.Fatalf("member %d business without a known leader = %d %q", m.id, status, header.Get(businessRefusalHeader))
		}
	}
}

// A failed probe closes the forward transport's idle connections only: a
// long answer streaming from the leader through the follower goes on.
func TestFailedRouteProbeLeavesStreamsOpen(t *testing.T) {
	c := newForwardCluster(t, 1, 2)
	proxy := newCutProxy(t, c.members[1].route.Addr().String())
	c.members[2].forward.SetMemberRoute(1, proxy.addr())
	c.lead(1)
	follower, leader := c.members[2], c.members[1]
	resp, err := http.Get(follower.public.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "first from 1\n" {
		t.Fatalf("stream = %q, %v", line, err)
	}
	var streamed *http.Request
	for streamed == nil {
		select {
		case r := <-leader.seen:
			if r.URL.Path == "/stream" {
				streamed = r
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the leader never served the stream")
		}
	}
	// The route stops taking new connections and keeps the stream's. With
	// the idle ones closed, every probe has to dial, and fails.
	proxy.refuseNew.Store(true)
	if transport, ok := follower.forward.proxyTo(1).Transport.(*http.Transport); ok {
		transport.CloseIdleConnections()
	}
	waitReadyz(t, follower, http.StatusServiceUnavailable, refusalLeaderUnreachable, 20*time.Second)
	if err := streamed.Context().Err(); err != nil {
		t.Fatalf("the stream's request ended when probes failed: %v", err)
	}
}

// On the member route the probe path needs a member certificate and an
// admitted member, and says whether the member reached leads.
func TestMemberReachAnswersOnlyAdmittedMembers(t *testing.T) {
	c := newForwardCluster(t, 1, 2, 3)
	c.lead(1)
	reach := func(from *forwardMember, to *forwardMember) (int, string) {
		t.Helper()
		config := &tls.Config{Certificates: []tls.Certificate{from.cert}, RootCAs: c.pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13}
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: config}, Timeout: 5 * time.Second}
		resp, err := client.Get("https://" + to.route.Addr().String() + memberReachPath)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode, resp.Header.Get(businessRefusalHeader)
	}
	if status, _ := reach(c.members[2], c.members[1]); status != http.StatusNoContent {
		t.Fatalf("the leader answered the probe %d; want 204", status)
	}
	if status, refusal := reach(c.members[2], c.members[3]); status != http.StatusServiceUnavailable || refusal != refusalNotTheLeader {
		t.Fatalf("a member that does not lead answered the probe %d %q", status, refusal)
	}
	before := c.refused(refusalNotTheLeader)
	reach(c.members[2], c.members[3])
	if got := c.refused(refusalNotTheLeader); got != before {
		t.Fatalf("a probe was counted as refused business: %d -> %d", before, got)
	}
	c.members[1].admit.Store(false)
	if status, _ := reach(c.members[2], c.members[1]); status != http.StatusForbidden {
		t.Fatalf("the leader answered a member it does not admit %d; want 403", status)
	}
	plain := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: c.pool, ServerName: "127.0.0.1"}}, Timeout: 5 * time.Second}
	if resp, err := plain.Get("https://" + c.members[1].route.Addr().String() + memberReachPath); err == nil {
		resp.Body.Close()
		t.Fatalf("a caller without a member certificate was answered %d", resp.StatusCode)
	}
}

// fakeLeaderSessions is the control-plane end a follower's agent relay
// attaches to: the server side of the agent handshake, nothing more.
type fakeLeaderSessions struct{ attached atomic.Int64 }

func (l *fakeLeaderSessions) serve(conn net.Conn, sessionID string, leader uint64) {
	sess, err := yamux.Server(conn, yamux.DefaultConfig(), nil)
	if err != nil {
		return
	}
	defer sess.Close()
	ctrl, err := sess.AcceptStream()
	if err != nil {
		return
	}
	in := bufio.NewReader(ctrl)
	if _, err := in.ReadString('\n'); err != nil { // stream header
		return
	}
	if _, err := in.ReadString('\n'); err != nil { // hello
		return
	}
	l.attached.Add(1)
	fmt.Fprintf(ctrl, `{"t":"registered","d":{"node_uuid":"n","session_id":%q,"member":%d}}`+"\n", sessionID, leader)
	fmt.Fprintf(ctrl, `{"t":"hello","d":{"member":%d}}`+"\n", leader)
	_, _ = io.Copy(io.Discard, in)
}

// relayAgentsThrough gives member m an agent relay whose sessions attach to
// a fake leader end.
func relayAgentsThrough(m *forwardMember, leader *fakeLeaderSessions) {
	f := m.forward
	relay := &memberAgentRelay{forward: f, remote: func(r *http.Request) string { return r.RemoteAddr }}
	relay.relay = hub.NewAgentRelay(nil, func(_ context.Context, _, sessionID, _ string) (net.Conn, uint64, bool, error) {
		id, known := f.observedLeader()
		if !known {
			return nil, 0, false, nil
		}
		near, far := net.Pipe()
		go leader.serve(far, sessionID, id)
		return near, id, true, nil
	}, f.observedLeader)
	f.agents = relay
}

type relayedAgentConn struct {
	sess *yamux.Session
	ctrl *yamux.Stream
	in   *bufio.Reader
}

// dialAgent opens an agent's control connection through m's public listener
// and reads the handshake. status is the HTTP status of a refused upgrade.
func dialAgent(t *testing.T, m *forwardMember) (*relayedAgentConn, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	//nolint:bodyclose // coder/websocket.Dial owns handshake bodies; NetConn below owns the upgraded connection.
	ws, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(m.public.URL, "http")+agentConnectPath+"?lane=ctrl", nil)
	if err != nil {
		if resp != nil {
			return nil, resp.StatusCode
		}
		t.Fatalf("agent dial: %v", err)
	}
	sess, err := yamux.Client(wsconn.Wrap(websocket.NetConn(context.Background(), ws, websocket.MessageBinary)), yamux.DefaultConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	ctrl, err := sess.OpenStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(ctrl, `{"kind":"ctrl"}`+"\n"+`{"t":"hello","d":{"node_token":"tok","proto_min":1,"proto_max":9}}`+"\n")
	a := &relayedAgentConn{sess: sess, ctrl: ctrl, in: bufio.NewReader(ctrl)}
	for _, want := range []string{`"t":"registered"`, `"t":"hello"`} {
		_ = ctrl.SetReadDeadline(time.Now().Add(10 * time.Second))
		line, err := a.in.ReadString('\n')
		if err != nil || !strings.Contains(line, want) {
			t.Fatalf("agent handshake: %q, %v; want %s", line, err, want)
		}
	}
	return a, http.StatusSwitchingProtocols
}

// connected reports whether the agent's connection is still open after
// waiting for.
func (a *relayedAgentConn) connected(waitFor time.Duration) bool {
	_ = a.ctrl.SetReadDeadline(time.Now().Add(waitFor))
	_, err := a.in.ReadString('\n')
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

// The agents a follower relays cannot reach the leader either once its route
// is down, and an entry layer does not end their sessions when it marks the
// member down. The follower ends them itself, once when the route goes down,
// so they dial the entry again and reach a member that can serve them; it
// refuses new ones while the route stays down. While the route carries, the
// probes leave relayed sessions alone.
func TestFollowerWithoutARouteToTheLeaderEndsTheAgentSessionsItRelays(t *testing.T) {
	c := newForwardCluster(t, 1, 2)
	proxy := newCutProxy(t, c.members[1].route.Addr().String())
	c.members[2].forward.SetMemberRoute(1, proxy.addr())
	follower := c.members[2]
	leader := &fakeLeaderSessions{}
	relayAgentsThrough(follower, leader)
	c.lead(1)
	agent, _ := dialAgent(t, follower)
	if !agent.connected(3 * memberReachInterval) {
		t.Fatal("a relayed agent session was ended while the route to the leader carried")
	}
	if n := follower.forward.agents.relay.Count(); n != 1 {
		t.Fatalf("the follower relays %d agent sessions, want 1", n)
	}

	proxy.setCut(true)
	waitReadyz(t, follower, http.StatusServiceUnavailable, refusalLeaderUnreachable, 20*time.Second)
	if agent.connected(5 * time.Second) {
		t.Fatal("the relayed agent session stayed open after the route to the leader went down")
	}
	for deadline := time.Now().Add(10 * time.Second); follower.forward.agents.relay.Count() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the follower still relays %d agent sessions with its route down", follower.forward.agents.relay.Count())
		}
	}
	if _, status := dialAgent(t, follower); status != http.StatusServiceUnavailable {
		t.Fatalf("a new agent connection with the route down was answered %d, want 503", status)
	}
	attached := leader.attached.Load()

	proxy.setCut(false)
	waitReadyz(t, follower, http.StatusOK, "", 20*time.Second)
	again, _ := dialAgent(t, follower)
	if !again.connected(3 * memberReachInterval) {
		t.Fatal("an agent relayed after the route came back was ended")
	}
	if got := leader.attached.Load(); got != attached+1 {
		t.Fatalf("the leader end saw %d attachments after recovery, want %d", got, attached+1)
	}
}

// oldLeaderRoute is the member route of a leader whose executable predates
// the probe: it admits the member's certificate and, knowing no reach path,
// answers it as any request without a forwarded client address: 400.
func oldLeaderRoute(t *testing.T, c *forwardCluster, id uint64) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cert := c.certificate(fmt.Sprintf("member-%d", id), int64(id)+10)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forwarded request names no client address", http.StatusBadRequest)
	})}
	config := &tls.Config{Certificates: []tls.Certificate{cert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: c.pool, MinVersion: tls.VersionTLS13}
	go func() { _ = server.Serve(tls.NewListener(ln, config)) }()
	t.Cleanup(func() { _ = server.Close() })
	return ln.Addr().String()
}

// In a rolling upgrade the followers may run the probe before the leader
// knows it. Such a leader answers the probe, as it answers any request it
// cannot place, with 400: the route carries, so the follower stays ready
// and keeps the agent sessions it relays.
func TestFollowerStaysReadyWithALeaderThatPredatesTheProbe(t *testing.T) {
	c := newForwardCluster(t, 2)
	follower := c.members[2]
	follower.forward.SetMemberRoute(9, oldLeaderRoute(t, c, 9))
	relayAgentsThrough(follower, &fakeLeaderSessions{})
	c.lead(9)
	agent, _ := dialAgent(t, follower)
	if !agent.connected(3 * memberReachInterval) {
		t.Fatal("a relayed agent session was ended while an older leader answered the probe")
	}
	if status, refusal := readyz(t, follower); status != http.StatusOK {
		t.Fatalf("readyz with a leader that predates the probe = %d %q; want 200", status, refusal)
	}
	if reach := follower.forward.reach.Load(); reach == nil || reach.down || reach.failures != 0 {
		t.Fatalf("the probe verdict on a leader that predates it = %+v; want reachable", reach)
	}
}
