package hub

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// fakeObservations is a member's leader observation the test moves by hand.
type fakeObservations struct {
	mu      sync.Mutex
	started uint64
	latest  uint64
	self    bool
}

func (o *fakeObservations) Started() uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.started
}

func (o *fakeObservations) Latest() (uint64, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.latest, o.self
}

// observe records one observation, started and answered now.
func (o *fakeObservations) observe(self bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.started++
	o.latest, o.self = o.started, self
}

// graceClock is the hub's clock in these tests: the expiry scan runs by
// hand (writeDueOffline) at the times the test sets.
type graceClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *graceClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *graceClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// graceMember is a leader's hub with the reconnect grace on, its agents
// attached through the leader's own in-process relay (soak S20's path).
type graceMember struct {
	h     *Hub
	obs   *fakeObservations
	clock *graceClock
	uuid  string
	token string
	srv   *httptest.Server
}

func newGraceMember(t *testing.T, grace time.Duration) *graceMember {
	t.Helper()
	h := newTestHub(t)
	m := &graceMember{h: h, obs: &fakeObservations{}, clock: &graceClock{now: time.Now()}}
	// The grace and the gateway's wait read the same clock: the end recorded
	// as last-seen is measured against it (Reconnecting).
	h.offline.clock = m.clock.Now
	h.now = m.clock.Now
	h.SetReconnectGrace(ReconnectGraceConfig{Grace: grace, ObserveWithin: 3 * time.Second, Observations: m.obs})
	m.uuid, m.token = newTestNode(t, h.store)
	attach := func(_ context.Context, lane, sessionID, remote string) (net.Conn, uint64, bool, error) {
		return h.RelayInProcess(lane, sessionID, remote), 1, true, nil
	}
	relay := NewAgentRelay(nil, attach, func() (uint64, bool) { return 1, true })
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { relay.ServeWS(w, req, "198.51.100.7:4242") }))
	// The heartbeat queue records the end as the node's last-seen time; the
	// expiry scan runs by hand.
	ctx, cancel := context.WithCancel(context.Background())
	queued := make(chan struct{})
	go func() { defer close(queued); h.touchQ.run(ctx) }()
	t.Cleanup(func() { relay.Close(); m.srv.Close(); h.StopSessions(); cancel(); <-queued })
	return m
}

// connect attaches the agent and returns a function that drops its
// connection and waits until its session left the table.
func (m *graceMember) connect(t *testing.T) (drop func()) {
	t.Helper()
	ctrl, _, synced := dialCtrlLaneWithCaps(t, m.srv, m.token, nil)
	<-synced
	s := m.h.session(m.uuid)
	if s == nil {
		t.Fatal("no session")
	}
	return func() {
		_ = ctrl.Close()
		waitFor(t, sessionEndWait, func() bool { return m.h.session(m.uuid) == nil && m.fenced() }, "the session to leave the table")
		if reason := s.endedFor(); reason != retireSessionClosed {
			t.Fatalf("the session ended as %q, want %q (sessions now: %v)", reason, retireSessionClosed, m.h.session(m.uuid) != nil)
		}
	}
}

// fenced reports whether the node's record, if any, may be claimed.
func (m *graceMember) fenced() bool {
	m.h.offline.mu.Lock()
	defer m.h.offline.mu.Unlock()
	rec := m.h.offline.pending[m.uuid]
	return rec == nil || rec.fenced
}

func (m *graceMember) pending() bool {
	m.h.offline.mu.Lock()
	defer m.h.offline.mu.Unlock()
	return m.h.offline.pending[m.uuid] != nil
}

func (m *graceMember) node(t *testing.T) *store.Node {
	t.Helper()
	n, err := m.h.store.NodeByUUID(m.uuid)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// The network between an agent and the leader is cut: the leader judges the
// connection dead first, and the agent registers again through another
// member a few seconds later (soak S20). Within the reconnect grace the node
// is never written offline (ADR 0110 decision 12, GWKS-786). Before the
// grace the leader wrote it offline as soon as the session ended.
//
//	go test ./internal/server/hub -count=1 -run '^TestAnAgentBackWithinTheReconnectGraceIsNeverWrittenOffline$'
func TestAnAgentBackWithinTheReconnectGraceIsNeverWrittenOffline(t *testing.T) {
	m := newGraceMember(t, 20*time.Second)
	writes := watchNodeOffline(t, m.h.store, m.uuid)
	drop := m.connect(t)
	drop()
	m.clock.advance(5 * time.Second)
	m.obs.observe(true)
	m.h.writeDueOffline()
	writes.none(t)
	if !m.h.Reconnecting(m.uuid) {
		t.Fatal("the gateway does not wait for the node during the grace")
	}

	m.connect(t)
	if m.pending() {
		t.Fatal("the registration left the offline write pending")
	}
	m.clock.advance(time.Minute)
	m.obs.observe(true)
	m.h.writeDueOffline()
	m.obs.observe(true)
	m.h.writeDueOffline()
	writes.none(t)
	if n := m.node(t); n.State != store.NodeStateOnline {
		t.Fatalf("the node is %s after the agent came back", n.State)
	}
}

// An agent that does not come back is written offline once the grace ran
// out and an observation started after it saw this member leading; its
// last-seen time is the end, the same as an offline write at the end, so
// failover counts from there (ADR 0110 decision 12.5).
//
//	go test ./internal/server/hub -count=1 -run '^TestAnAgentGoneIsWrittenOfflineAfterTheReconnectGrace$'
func TestAnAgentGoneIsWrittenOfflineAfterTheReconnectGrace(t *testing.T) {
	const grace = 20 * time.Second
	m := newGraceMember(t, grace)
	drop := m.connect(t)
	ended := m.clock.Now()
	drop()
	waitFor(t, sessionEndWait, func() bool {
		n := m.node(t)
		return n.LastSeenAt != nil && n.LastSeenAt.Equal(ended)
	}, "the end to become the node's last-seen time")

	m.clock.advance(grace - time.Second)
	m.obs.observe(true)
	m.h.writeDueOffline()
	if n := m.node(t); n.State != store.NodeStateOnline {
		t.Fatalf("the node was written %s before the grace ran out", n.State)
	}
	m.clock.advance(time.Second)
	m.h.writeDueOffline() // due: notes the observations started so far
	if n := m.node(t); n.State != store.NodeStateOnline {
		t.Fatal("the node was written offline on an observation started before the deadline")
	}
	m.obs.observe(true)
	m.h.writeDueOffline()
	n := m.node(t)
	if n.State != store.NodeStateOffline {
		t.Fatalf("the node is %s after the grace and an observation of this member leading", n.State)
	}
	if n.LastSeenAt == nil || !n.LastSeenAt.Equal(ended) {
		t.Fatalf("the offline node's last-seen time is %v, want the end %v", n.LastSeenAt, ended)
	}
	if m.pending() {
		t.Fatal("a record is left after the write")
	}
}

// A member that no longer leads by the time the grace runs out does not
// write: the node belongs to the new leader, and the stale sweep has an
// agent that really vanished (ADR 0110 decision 12.6).
//
//	go test ./internal/server/hub -count=1 -run '^TestAnOfflineWriteIsDroppedWhenThisMemberNoLongerLeads$'
func TestAnOfflineWriteIsDroppedWhenThisMemberNoLongerLeads(t *testing.T) {
	for _, tc := range []struct {
		name    string
		observe func(o *fakeObservations)
	}{
		{"another member leads", func(o *fakeObservations) { o.observe(false) }},
		{"no observation", func(*fakeObservations) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newGraceMember(t, 20*time.Second)
			writes := watchNodeOffline(t, m.h.store, m.uuid)
			drop := m.connect(t)
			drop()
			m.clock.advance(20 * time.Second)
			m.h.writeDueOffline()
			tc.observe(m.obs)
			m.clock.advance(3 * time.Second)
			m.h.writeDueOffline()
			writes.none(t)
			if m.pending() {
				t.Fatal("the record outlived the observation that dropped it")
			}
		})
	}
}

// A registration that arrives while the write is in flight waits for it, so
// the online write lands last; ForgetAll leaves a record in flight to its
// writer, so the waiting registration does not hang.
//
//	go test ./internal/server/hub -count=1 -run '^TestARegistrationWaitsForAnOfflineWriteInFlight$'
func TestARegistrationWaitsForAnOfflineWriteInFlight(t *testing.T) {
	var g offlineGrace
	g.cfg.Observations = &fakeObservations{}
	s := &Session{NodeUUID: "n1"}
	at := time.Unix(100, 0)
	rec := g.placeLocked(s, at, 0)
	if rec.writing {
		t.Fatal("a cluster record was claimed by its owner")
	}
	if !g.markFenced("n1", rec) {
		t.Fatal("the record was not there to mark")
	}
	g.mu.Lock()
	rec.writing = true // claimed by the scan
	g.mu.Unlock()
	done, _ := g.takeLocked("n1")
	if done == nil {
		t.Fatal("the registration did not wait for the write in flight")
	}
	g.ForgetAll()
	select {
	case <-done:
		t.Fatal("done closed before the write finished")
	default:
	}
	g.finish("n1", rec)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the registration still waits after the write finished")
	}
	if again, had := g.takeLocked("n1"); again != nil || had || len(g.pending) != 0 {
		t.Fatal("a record is left after the write")
	}

	// A record not yet claimed is canceled by the registration, and a
	// session that fences its reports afterwards does not revive it.
	rec = g.placeLocked(s, at, time.Minute)
	if again, had := g.takeLocked("n1"); again != nil || !had {
		t.Fatal("the registration waited for a record not in flight, or found none")
	}
	if g.markFenced("n1", rec) {
		t.Fatal("a canceled record was marked fenced")
	}
}

// Which ends wait out the grace: only a direct session's connection ending.
// The member route keeps the node (decision 11) and places nothing; a
// server_dial session, revoked and a write timeout are due at the end.
//
//	go test ./internal/server/hub -count=1 -run '^TestOnlyADirectConnectionEndWaitsOutTheGrace$'
func TestOnlyADirectConnectionEndWaitsOutTheGrace(t *testing.T) {
	g := offlineGrace{cfg: ReconnectGraceConfig{Grace: time.Minute}}
	for _, tc := range []struct {
		path   sessionPath
		reason string
		want   time.Duration
	}{
		{sessionPath{}, retireSessionClosed, time.Minute},
		{sessionPath{}, endCtrlWriteFailed, time.Minute},
		{sessionPath{}, endCtrlWriteTimeout, 0},
		{sessionPath{}, endRevoked, 0},
		{sessionPath{serverDial: true}, retireSessionClosed, 0},
		{sessionPath{memberRoute: true}, endRevoked, 0},
	} {
		s := &Session{path: tc.path}
		if got := g.graceFor(s, tc.reason); got != tc.want {
			t.Errorf("%+v %s: grace %s, want %s", tc.path, tc.reason, got, tc.want)
		}
	}
	if got := (&offlineGrace{}).graceFor(&Session{}, retireSessionClosed); got != 0 {
		t.Errorf("a single server waits %s", got)
	}
	if got := ReconnectGrace(func(d time.Duration) time.Duration { return d }); got != 20*time.Second {
		t.Errorf("the grace on an unstretched tier is %s, want 20s", got)
	}
}

// A thousand agents lost at once (an entry failing) are written in batches
// of at most nodeQueueBatchMax, one transaction each, not one per node.
//
//	go test ./internal/server/hub -count=1 -run '^TestDueOfflineWritesAreBatched$'
func TestDueOfflineWritesAreBatched(t *testing.T) {
	h := newTestHub(t)
	obs := &fakeObservations{}
	clock := &graceClock{now: time.Unix(1000, 0)}
	h.offline.clock = clock.Now
	h.SetReconnectGrace(ReconnectGraceConfig{Grace: time.Second, ObserveWithin: time.Second, Observations: obs})
	const nodes = 1000
	for i := range nodes {
		n, _, err := h.store.CreateNodePending(fmt.Sprintf("n%d", i))
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.SetNodeState(n.UUID, store.NodeStateOnline); err != nil {
			t.Fatal(err)
		}
		h.mu.Lock()
		rec := h.offline.placeLocked(&Session{NodeUUID: n.UUID}, clock.Now(), time.Second)
		h.mu.Unlock()
		h.offline.markFenced(n.UUID, rec)
	}
	clock.advance(time.Second)
	h.writeDueOffline() // due: notes the observations started so far
	obs.observe(true)
	if n := h.writeDueOfflineBatch(); n != nodeQueueBatchMax {
		t.Fatalf("one write took %d nodes, want a batch of %d", n, nodeQueueBatchMax)
	}
	h.writeDueOffline()
	h.offline.mu.Lock()
	left := len(h.offline.pending)
	h.offline.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d records left after the scan", left)
	}
	all, err := h.store.ListNodes()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range all {
		if n.State != store.NodeStateOffline {
			t.Fatalf("node %s is %s after the scan", n.Name, n.State)
		}
	}
}

// A record is claimed only once its owner fenced its reports: a status
// report validated before the end writes online, and must land before the
// offline write, as deregister ordered them before the grace.
//
//	go test ./internal/server/hub -count=1 -run '^TestTheScanWaitsForTheOwnerToFenceItsReports$'
func TestTheScanWaitsForTheOwnerToFenceItsReports(t *testing.T) {
	obs := &fakeObservations{}
	g := offlineGrace{cfg: ReconnectGraceConfig{Grace: time.Second, ObserveWithin: time.Minute, Observations: obs}}
	at := time.Unix(100, 0)
	rec := g.placeLocked(&Session{NodeUUID: "n1"}, at, 0)
	none := func(string) bool { return false }
	for range 2 {
		obs.observe(true)
		if claimed, _ := g.claimDue(at.Add(time.Minute), nodeQueueBatchMax, none); len(claimed) != 0 {
			t.Fatal("the scan claimed a record whose owner had not fenced its reports")
		}
	}
	g.markFenced("n1", rec)
	g.claimDue(at.Add(time.Minute), nodeQueueBatchMax, none) // due: notes the observations so far
	obs.observe(true)
	if claimed, _ := g.claimDue(at.Add(time.Minute), nodeQueueBatchMax, none); claimed["n1"] != rec {
		t.Fatal("the fenced record was not claimed after an observation of this member leading")
	}
}
