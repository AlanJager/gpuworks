//go:build linux && dqlite

package app

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/version"
)

var (
	chainVersion = version.Version
	chainEdition = version.Edition
)

// chainServedByHeader names the member whose API router answered. Only the
// test sets it, around the router, so a client sees which process served it.
const chainServedByHeader = "X-Test-Served-By"

var chainClient = &http.Client{Transport: &http.Transport{DisableCompression: true}}

// The outer chain of a cluster member, through the real components, against
// the table in member_chain_contract_table_test.go. Each member is assembled
// as a closed member and its business generation are:
//
//   - the public listener serves the business gate (material requirement,
//     refusal record and upgrade progress set, as newWaitingClosedMemberApp
//     sets them);
//   - the generation installs withinGeneration(memberHandler(router)), whose
//     memberRuntime.handler builds the member forward, its agent relay and
//     memberServiceHandler on both ends of the member route;
//   - the router is api.Router on a store of the replicated backend, run by
//     the real database process, with the member's own hub as its agent
//     connect handler;
//   - members reach each other over the real mutual-TLS member route.
//
// What stands in for production: the leader each member observes is set by
// the test instead of read from the database; one store serves every member,
// as the members share one database; the material proof is a function the
// test answers; the member route's certificates come from a test authority
// and every member is admitted; the upgrade progress reads fixed facts.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestMemberOuterChainContract$'
func TestMemberOuterChainContract(t *testing.T) {
	requireChainDatabaseHelper(t)
	st := openChainStore(t)
	signer, token := memberAdminSession(t, st, "outer-chain-contract")
	for _, state := range chainStates {
		cells := chainExpectations[state]
		t.Run(state, func(t *testing.T) {
			c := newChainCluster(t, st, signer, state)
			t.Run("paths", func(t *testing.T) {
				for _, path := range chainPaths {
					want, ok := cells[path.name]
					if !ok {
						continue // listed at the end of the table, if a ticket adds it
					}
					t.Run(path.name, func(t *testing.T) {
						t.Parallel()
						c.checkCell(t, token, path, want)
					})
				}
			})
			if _, ok := cells[chainInvariant]; ok {
				t.Run(chainInvariant, func(t *testing.T) { c.checkInvariant(t, token) })
			}
		})
	}
}

// openChainStore is the replicated backend: the store runs on the database
// process, as a member's does.
func openChainStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.OpenRuntimeWith(t.Context(), filepath.Join(t.TempDir(), "gpuworks.db"), bus.New(), store.OpenOptions{Backend: store.ReplicatedBackend()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	return st
}

// requireChainDatabaseHelper skips without the database process, which this
// repository does not build; under GPUWORKS_TEST_STRICT=1 its absence fails.
func requireChainDatabaseHelper(t *testing.T) {
	t.Helper()
	path := os.Getenv("GPUWORKS_DQLITE_BIN")
	if info, err := os.Stat(path); path != "" && err == nil && info.Mode().IsRegular() {
		return
	}
	if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
		t.Fatal("GPUWORKS_DQLITE_BIN must name the gpuworks-dqlite executable")
	}
	t.Skip("GPUWORKS_DQLITE_BIN does not name the gpuworks-dqlite executable")
}

// Every state has exactly one entry for every path class and for its
// readiness invariant: a cell in the table, or a gap naming the ticket or ADR
// whose change adds it. A cell dropped from the table without a gap fails.
func TestMemberOuterChainTableIsComplete(t *testing.T) {
	names := []string{chainInvariant}
	for _, path := range chainPaths {
		if slices.Contains(names, path.name) {
			t.Fatalf("path class %q is listed twice", path.name)
		}
		names = append(names, path.name)
	}
	if len(chainExpectations) != len(chainStates) {
		t.Fatalf("%d rows for %d states", len(chainExpectations), len(chainStates))
	}
	seen := map[[2]string]string{}
	place := func(state, name, where string) {
		t.Helper()
		if !slices.Contains(chainStates, state) {
			t.Fatalf("%s: %q is not a state", where, state)
		}
		if !slices.Contains(names, name) {
			t.Fatalf("%s: state %q names %q, which is not a path class", where, state, name)
		}
		key := [2]string{state, name}
		if before, ok := seen[key]; ok {
			t.Fatalf("state %q, %q is both %s and %s", state, name, before, where)
		}
		seen[key] = where
	}
	for state, cells := range chainExpectations {
		for name := range cells {
			place(state, name, "in the table")
		}
	}
	for _, gap := range chainGaps {
		if !strings.HasPrefix(gap.ticket, "GWKS-") && !strings.HasPrefix(gap.ticket, "ADR ") {
			t.Fatalf("gap %q/%q names no ticket or ADR: %q", gap.state, gap.path, gap.ticket)
		}
		place(gap.state, gap.path, "a gap for "+gap.ticket)
	}
	for _, state := range chainStates {
		for _, name := range names {
			if _, ok := seen[[2]string{state, name}]; !ok {
				t.Errorf("state %q has neither a cell nor a gap for %q", state, name)
			}
		}
	}
}

type chainCluster struct {
	members map[uint64]*chainMember
	nodes   atomic.Int64
	st      *store.Store
}

type chainMember struct {
	id      uint64
	gate    *businessHandlerGate
	hub     *hub.Hub
	runtime *memberRuntime
	public  *httptest.Server
	route   net.Listener
	// leader is what this member observes; 0 is "no answer".
	leader atomic.Uint64
	// asked counts the member questions this member's route answered.
	asked atomic.Int64
	// proof is the member's material proof: its clock jumps past its window
	// when lapsed is set, and each attempt returns answer.
	proof  *materialEligibility
	lapsed *atomic.Bool
	// ahead moves the proof's clock forward, as the time a renewal has not
	// yet answered for (member_chain_states_test.go).
	ahead  *atomic.Int64
	answer atomic.Pointer[proofAnswer]
	// closed is the closed member around this member's generation, in the
	// states that need one (member_chain_grace_test.go).
	closed *App
}

func (c *chainCluster) member(id uint64) *chainMember { return c.members[id] }

// newChainCluster is two members, 1 and 2, put in state as seen by member 1.
func newChainCluster(t *testing.T, st *store.Store, signer *auth.TokenSigner, state string) *chainCluster {
	t.Helper()
	authority := newForwardCluster(t)
	log := slog.New(slog.DiscardHandler)
	c := &chainCluster{members: map[uint64]*chainMember{}, st: st}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for _, id := range []uint64{1, 2} {
		m := &chainMember{id: id, lapsed: &atomic.Bool{}, ahead: &atomic.Int64{}}
		m.answer.Store(&proofAnswer{ready: true})
		refusals := newBusinessRefusals()
		refusals.log.Store(log)
		clock := time.Now()
		lapsed, ahead := m.lapsed, m.ahead
		eligibility := newMaterialEligibility(func() time.Time {
			if lapsed.Load() {
				return clock.Add(materialEligibilityWindow)
			}
			return clock.Add(time.Duration(ahead.Load()))
		}, func(context.Context) (bool, error) { a := m.answer.Load(); return a.ready, a.err }, time.Hour)
		m.proof = eligibility
		if ready, err := eligibility.Reprove(ctx); err != nil || !ready {
			t.Fatalf("member %d material proof: %t %v", id, ready, err)
		}
		m.gate = newBusinessHandlerGate(log)
		m.gate.refusals = refusals
		m.gate.requireMaterialEligibility()
		m.gate.setMaterialEligibility(eligibility)
		hold := newClusterUpgradeHold(log)
		m.gate.hold = hold
		hold.setBusinessOpen(m.gate.openUnrecorded)
		// The upgrade facts agree with the member's state: an upgrade window
		// while its business is closed for one, serving otherwise.
		phase := store.MaintenanceServing
		if id == 1 && state == stateClusterUpgrade {
			phase = store.MaintenanceFrozen
		}
		m.gate.upgradeProgress = newClusterUpgradeProgress(&fakeUpgradeProgress{status: upgradeFacts(phase, 1, 1)})
		m.hub = hub.New(st, log)
		business := &App{store: st, hub: m.hub, log: log, memberState: memberState{materialEligibility: eligibility}}
		m.runtime = &memberRuntime{business: business, borrowed: true, refusals: refusals, route: &memberRoute{}, gate: m.gate, upgradeHold: hold}
		m.gate.followMemberRoute(m.runtime.route)
		business.ha = m.runtime
		// The member's answers come from the router, as New wires them.
		assets := newChainEntryAssets(t, business)
		router := api.Router(api.Deps{Store: st, AuthSigner: signer, AgentConnect: m.hub.ServeWS,
			InstallSh: assets.installScript, UIHandler: assets.ui,
			Health: api.HealthHooks{SessionCount: m.hub.SessionCount, MemberAnswers: business.memberHealthAnswers()}})
		handler := business.memberHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(chainServedByHeader, fmt.Sprint(id))
			router.ServeHTTP(w, r)
		}))
		forward := m.runtime.forward
		if forward == nil {
			t.Fatal("the member handler built no member forward")
		}
		forward.leader = func(context.Context) (uint64, error) {
			if leader := m.leader.Load(); leader != 0 {
				return leader, nil
			}
			return 0, errors.New("no leader observed")
		}
		forward.answers = func(name string) MemberAnswerer {
			if name != chainAskedModule {
				return nil
			}
			return func(context.Context, []byte) ([]byte, error) {
				m.asked.Add(1)
				return []byte("answered"), nil
			}
		}
		cert := authority.certificate(fmt.Sprintf("member-%d", id), int64(id)+10)
		if id == 1 && state == stateCertificateExpired {
			cert = expiredCertificate(t, authority, fmt.Sprintf("member-%d", id), int64(id)+10)
		}
		if id == 1 && state == stateClockSkew {
			// Member 1's wall clock, which its clock verdict reads; the
			// leader's answers carry the real time.
			forward.now = func() time.Time { return time.Now().Add(chainClockAhead) }
		}
		serverTLS := &tls.Config{Certificates: []tls.Certificate{cert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: authority.pool, MinVersion: tls.VersionTLS13}
		peerTLS := func(context.Context, uint64, string) (*tls.Config, error) {
			return &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: authority.pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13}, nil
		}
		admit := func(context.Context, *x509.Certificate) error { return nil }
		if err := forward.SetMemberSecureTransport(id, serverTLS, peerTLS, admit); err != nil {
			t.Fatal(err)
		}
		route, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		m.route = route
		m.public = httptest.NewServer(m.gate)
		generation := withinGeneration(ctx, handler)
		install := true
		if id == 1 {
			switch state {
			case stateNoGeneration:
				install = false
			case stateClusterUpgrade:
				install = false
				m.gate.clusterUpgrade.Store(true)
			case stateProofLapsed:
				lapsed.Store(true)
			case stateProofHeadroom:
				ahead.Store(int64(chainInHeadroom(eligibility)))
				if ready, reason, _ := eligibility.readiness(); ready || reason != "headroom" || !eligibility.Eligible() {
					t.Fatalf("member 1's proof is not in its readiness margin: ready %t, %q, eligible %t", ready, reason, eligibility.Eligible())
				}
			case stateUpgradeBlocked:
				lapsed.Store(true)
				hold.renewed(true, false, []renewalPeerOutcome{{2, renewalPeerAwaiting}})
			case stateUpgradeReopening:
				install = false
				hold.awaitSchema()
				hold.observePhase(store.MaintenanceServing, time.Hour)
			}
		}
		if install {
			m.gate.setBusinessHandler(generation)
		}
		c.members[id] = m
		if chainGraceMember[state] == id {
			m.enterGrace(t, st, log)
		}
	}
	routes := map[uint64]string{1: c.member(1).route.Addr().String(), 2: c.member(2).route.Addr().String()}
	unreachable := ""
	if state == stateForwardUnreachable {
		// Nothing listens where member 1 reaches member 2's route.
		dead, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		unreachable = dead.Addr().String()
		_ = dead.Close()
	}
	leader := uint64(2)
	if state == stateLeader {
		leader = 1
	}
	for _, m := range c.members {
		for peer, address := range routes {
			if m.id == 1 && peer == 2 && unreachable != "" {
				address = unreachable
			}
			m.runtime.forward.SetMemberRoute(peer, address)
		}
		if !(m.id == 1 && state == stateLeaderUnknown) {
			m.leader.Store(leader)
		}
		go func() { _ = m.runtime.forward.ServeMemberSessions(m.route) }()
	}
	t.Cleanup(func() {
		for _, m := range c.members {
			_ = m.runtime.forward.CloseMemberSessions(context.Background())
			m.public.Close()
			m.hub.StopSessions()
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for _, m := range c.members {
		want := m.leader.Load()
		for want != 0 {
			if observed, known := m.runtime.forward.observedLeader(); known && observed == want {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("member %d never observed leader %d", m.id, want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	c.awaitChainState(t, state)
	return c
}

// send is one request to member 1's public listener.
func (c *chainCluster) send(t *testing.T, token string, path chainPath) (*http.Response, string) {
	t.Helper()
	return c.sendTo(t, c.member(1), token, path)
}

// sendTo is one request to m's public listener.
func (c *chainCluster) sendTo(t *testing.T, m *chainMember, token string, path chainPath) (*http.Response, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var body io.Reader
	if path.body != "" {
		body = strings.NewReader(path.body)
	}
	req, err := http.NewRequestWithContext(ctx, path.method, m.public.URL+path.path, body)
	if err != nil {
		t.Fatal(err)
	}
	if path.auth {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if path.agent != "" {
		// The handshake an agent opens with; no agent follows it.
		key := make([]byte, 16)
		_, _ = rand.Read(key)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(key))
	}
	for key, value := range path.header {
		req.Header.Set(key, value)
	}
	// No transparent decompression: a probe such as an entry layer's health
	// check asks for none, and a path that does sets the header itself.
	resp, err := chainClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", path.method, path.path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return resp, ""
	}
	var reader io.Reader = resp.Body
	if resp.Header.Get("Content-Encoding") == "gzip" {
		unzipped, err := gzip.NewReader(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		reader = unzipped
	}
	out, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(out)
}

func (c *chainCluster) checkCell(t *testing.T, token string, path chainPath, want chainWant) {
	var problems []string
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if want.agentOn != 0 || want.agentNowhere {
		c.checkAgent(t, path.agent, want, report)
	} else {
		resp, body := c.send(t, token, path)
		checkAnswer(resp, body, want, report)
	}
	if strings.HasPrefix(path.path, memberRoutePrefix) {
		// Only this state's member route cells send one, so a count is theirs.
		for _, m := range c.members {
			if n := m.asked.Load(); n != 0 {
				report("member %d's route answered %d member questions sent to a public listener", m.id, n)
			}
		}
	}
	if len(problems) != 0 {
		t.Error(strings.Join(problems, "\n"))
	}
}

func checkAnswer(resp *http.Response, body string, want chainWant, report func(string, ...any)) {
	if resp.StatusCode != want.status {
		report("status %d, want %d (body %q)", resp.StatusCode, want.status, body)
	}
	if got := resp.Header.Get(businessRefusalHeader); !slices.Contains(strings.Split(want.refusal, "|"), got) {
		report("refusal %q, want %q", got, want.refusal)
	}
	servedBy := ""
	if want.servedBy != 0 {
		servedBy = fmt.Sprint(want.servedBy)
	}
	if got := resp.Header.Get(chainServedByHeader); got != servedBy {
		report("served by member %q, want %q", got, servedBy)
	}
	if want.noStore && resp.Header.Get("Cache-Control") != "no-store" {
		report("Cache-Control %q, want no-store", resp.Header.Get("Cache-Control"))
	}
	if want.retryAfter != "" && resp.Header.Get("Retry-After") != want.retryAfter {
		report("Retry-After %q, want %q", resp.Header.Get("Retry-After"), want.retryAfter)
	}
	if want.contentType != "" && resp.Header.Get("Content-Type") != want.contentType {
		report("Content-Type %q, want %q", resp.Header.Get("Content-Type"), want.contentType)
	}
	if want.body != "" && body != want.body {
		report("body %q, want %q", body, want.body)
	}
	if want.code == "" && len(want.fields) == 0 && len(want.absent) == 0 {
		return
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		report("body %q is not a JSON object: %v", body, err)
		return
	}
	if want.code != "" && doc["code"] != want.code {
		report("code %v, want %s", doc["code"], want.code)
	}
	for key, value := range want.fields {
		if doc[key] != value {
			report("%s is %v, want %v (body %s)", key, doc[key], value, strings.TrimSpace(body))
		}
	}
	for _, key := range want.absent {
		if _, ok := doc[key]; ok {
			report("%s is present (body %s)", key, strings.TrimSpace(body))
		}
	}
}

// checkAgent runs an agent's own connection code against member 1 and finds
// where its session, or its data lane, ends up.
func (c *chainCluster) checkAgent(t *testing.T, lane string, want chainWant, report func(string, ...any)) {
	t.Helper()
	node, token, err := c.st.CreateNodePending(fmt.Sprintf("chain-%d", c.nodes.Add(1)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			a := agentconn.New(agentconn.Credentials{ServerURL: c.member(1).public.URL, NodeUUID: node.UUID, NodeToken: token, DataLane: lane == agentData}, nil, nil, gpu.NoAccelerator{}, slog.New(slog.DiscardHandler))
			_ = a.Run(ctx)
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	defer func() { cancel(); <-done }()
	holds := func(m *chainMember) bool {
		if lane == agentData {
			return m.hub.DataLaneState(node.UUID) == "attached"
		}
		return m.hub.Online(node.UUID)
	}
	holders := func() []uint64 {
		var ids []uint64
		for _, id := range []uint64{1, 2} {
			if holds(c.member(id)) {
				ids = append(ids, id)
			}
		}
		return ids
	}
	if want.agentNowhere {
		time.Sleep(2 * time.Second)
		if ids := holders(); len(ids) != 0 {
			report("the agent's %s is held by members %v, want none", lane, ids)
		}
		return
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		ids := holders()
		if slices.Equal(ids, []uint64{want.agentOn}) {
			return
		}
		if time.Now().After(deadline) {
			report("the agent's %s is held by members %v, want only member %d", lane, ids, want.agentOn)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// checkInvariant: GET /api/v1/readyz answers 200 exactly when a business
// request sent now is served.
func (c *chainCluster) checkInvariant(t *testing.T, token string) {
	var business, readiness chainPath
	for _, path := range chainPaths {
		switch path.name {
		case "business read":
			business = path
		case "readyz":
			readiness = path
		}
	}
	ready, _ := c.send(t, token, readiness)
	served, _ := c.send(t, token, business)
	if isReady, isServed := ready.StatusCode == http.StatusOK, served.StatusCode/100 == 2; isReady != isServed {
		t.Errorf("readyz answers %d while business answers %d (refusal %q)", ready.StatusCode, served.StatusCode, served.Header.Get(businessRefusalHeader))
	}
}
