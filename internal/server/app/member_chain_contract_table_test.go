//go:build linux && dqlite

package app

import "net/http"

// This file is the one table of what a cluster member's public listener
// answers: every member state against every class of path. The driver is
// member_chain_contract_test.go; it serves each state through the real chain
// and checks each cell, and then the readiness invariant of the state.
//
// The table holds only cells the code meets, each asserted unconditionally.
// Every other state x path pair is in chainGaps, naming the ticket or ADR
// whose change adds it; that change moves the pair into the table, failing
// before its fix. Gaps are never run; TestMemberOuterChainTableIsComplete
// requires the table and the gaps together to cover every pair once.

// chainPath is one class of path a client, an entry layer or an agent sends
// to a member's public listener.
type chainPath struct {
	name   string
	method string
	path   string
	// auth sends the administrator's session token.
	auth bool
	body string
	// header is sent as well.
	header map[string]string
	// agent is set on the agent connect paths: the cell is checked by an
	// agent's own connection code (checkAgent), or by the handshake's
	// answer when the member refuses it.
	agent string
}

const (
	agentCtrl = "ctrl"
	agentData = "data"
)

// chainPaths are the classes of path, each with one representative.
var chainPaths = []chainPath{
	{name: "public healthz", method: http.MethodGet, path: "/healthz"},
	{name: "member healthz", method: http.MethodGet, path: "/api/v1/healthz", auth: true},
	// The same, from a client that takes a compressed answer, as a browser
	// and Go's HTTP client do.
	{name: "member healthz, gzip", method: http.MethodGet, path: "/api/v1/healthz", auth: true, header: map[string]string{"Accept-Encoding": "gzip"}},
	{name: "readyz", method: http.MethodGet, path: "/api/v1/readyz"},
	{name: "upgrade progress", method: http.MethodGet, path: ClusterUpgradeProgressPath},
	{name: "member ask", method: http.MethodPost, path: memberAskPrefix + chainAskedModule, body: "question"},
	{name: "member route path", method: http.MethodGet, path: "/_member/elsewhere"},
	{name: "agent ctrl connect", method: http.MethodGet, path: agentConnectPath + "?lane=ctrl", agent: agentCtrl},
	{name: "agent data connect", method: http.MethodGet, path: agentConnectPath + "?lane=data", agent: agentData},
	// Business, in ADR 0109's classes: auth, a read and a write. Inference
	// (/v1/*) is not a column: this router has no data plane.
	{name: "auth", method: http.MethodGet, path: "/api/v1/auth/me", auth: true},
	{name: "business read", method: http.MethodGet, path: "/api/v1/nodes", auth: true},
	{name: "business write", method: http.MethodPost, path: "/api/v1/nodes", auth: true, body: `{"name":"chain-write","server_url":"https://gpuworks.example:8800"}`},
}

// chainAskedModule is the module every member of the chain answers for, so
// a member question that reaches any member's route is seen.
const chainAskedModule = "chain_probe"

// The member states. Member 1 is the member under test; member 2 is the
// other member of the cluster.
const (
	stateLeader             = "leader"
	stateFollower           = "follower"
	stateNoGeneration       = "closed, no business generation"
	stateProofLapsed        = "closed, material proof lapsed"
	stateClusterUpgrade     = "closed for a cluster upgrade"
	stateLeaderUnknown      = "leader unknown"
	stateForwardUnreachable = "leader's member route unreachable"
	// ADR 0109 decision 9: a proof that ran out with no verdict keeps the
	// generation for a grace window; member 1 is in it, or member 1 is a
	// follower whose leader, member 2, is in it.
	stateProofGrace    = "closed, proof-expiry grace window"
	stateLeaderInGrace = "follower, leader in its proof-expiry grace window"
)

var chainStates = []string{stateLeader, stateFollower, stateNoGeneration, stateProofLapsed, stateClusterUpgrade, stateLeaderUnknown, stateForwardUnreachable,
	stateProofGrace, stateLeaderInGrace}

// chainGraceMember is, in the grace states, the member in the window.
var chainGraceMember = map[string]uint64{stateProofGrace: 1, stateLeaderInGrace: 2}

// chainWant is what one answer must be. Zero fields are not checked, except
// refusal and servedBy, which are always checked.
type chainWant struct {
	status int
	// refusal is the refusal code header; "" requires it absent, and
	// "a|b" takes either.
	refusal string
	// servedBy is the member whose API router answered; 0 requires that no
	// router answered.
	servedBy    uint64
	noStore     bool
	retryAfter  string
	contentType string
	// body is the exact body.
	body string
	// code is the product error code of a JSON error body.
	code string
	// fields are JSON members the body must have with these values; absent
	// are members it must not have.
	fields map[string]any
	absent []string
	// agentOn is, on an agent connect path the member accepts, the member
	// whose hub holds the agent's session (ctrl) or its attached data lane
	// (data); no other hub may hold it. agentNowhere instead requires that
	// no hub holds it while the agent keeps trying.
	agentOn      uint64
	agentNowhere bool
}

// chainInvariant is the readiness invariant of a state, in the place of a
// path class: GET /api/v1/readyz answers 200 exactly when a business request
// sent now is served.
const chainInvariant = "readyz agrees with business"

// The answers that repeat across states.
var (
	// liveOpen is the business service's own /healthz, with its counts.
	liveOpen = func(by uint64) chainWant {
		return chainWant{status: http.StatusOK, servedBy: by, contentType: "application/json",
			fields: map[string]any{"status": "ok", "version": chainVersion, "edition": chainEdition}}
	}
	// liveClosed is the gate's /healthz from the build alone.
	liveClosed = chainWant{status: http.StatusOK, noStore: true, contentType: "application/json",
		fields: map[string]any{"status": "ok", "version": chainVersion, "edition": chainEdition}, absent: []string{"nodes", "sessions"}}
	ready = func(by uint64) chainWant {
		return chainWant{status: http.StatusOK, servedBy: by, noStore: true, body: `{"status":"ready"}` + "\n"}
	}
	// notReady says when to come back, so an agent's connect returns then
	// rather than after its backoff.
	notReady = func(refusal string) chainWant {
		return chainWant{status: http.StatusServiceUnavailable, refusal: refusal, noStore: true, retryAfter: closedRetryAfter,
			body: "member business service is not ready\n"}
	}
	upgradeRefusal = chainWant{status: http.StatusServiceUnavailable, refusal: refusalClusterUpgrade, noStore: true, retryAfter: "5",
		code: "CLUSTER_UPGRADE_IN_PROGRESS"}
	progress = func(open bool) chainWant {
		return chainWant{status: http.StatusOK, noStore: true, contentType: "application/json", fields: map[string]any{"business_open": open}}
	}
	memberHealth = func(by uint64, businessReady bool) chainWant {
		return chainWant{status: http.StatusOK, servedBy: by, noStore: true, contentType: "application/json",
			fields: map[string]any{"status": "ok", "live": true, "business_ready": businessReady}}
	}
	// notPublic is a member route path on an open member: never forwarded,
	// never asked, and no router answers it.
	notPublic = chainWant{status: http.StatusNotFound}
	created   = func(by uint64) chainWant {
		return chainWant{status: http.StatusCreated, servedBy: by, contentType: "application/json"}
	}
	listed = func(by uint64) chainWant {
		return chainWant{status: http.StatusOK, servedBy: by, contentType: "application/json"}
	}
	me = func(by uint64) chainWant {
		return chainWant{status: http.StatusOK, servedBy: by, contentType: "application/json", fields: map[string]any{"username": "admin"}}
	}
	// holds marks an invariant cell: the invariant has no answer of its own.
	holds = chainWant{}
)

// closedCells is every cell of a member whose gate refuses business, for
// the refusal it gives business requests.
func closedCells(refusal string) map[string]chainWant {
	refused := notReady(refusal)
	return map[string]chainWant{
		"public healthz":       liveClosed,
		"member healthz":       refused,
		"member healthz, gzip": refused,
		"readyz":               refused,
		"upgrade progress":     progress(false),
		"agent ctrl connect":   refused,
		"agent data connect":   refused,
		"auth":                 refused,
		"business read":        refused,
		"business write":       refused,
		chainInvariant:         holds,
	}
}

// chainExpectations is the table: state, then path class.
var chainExpectations = map[string]map[string]chainWant{
	stateLeader: {
		"public healthz":       liveOpen(1),
		"member ask":           notPublic,
		"member route path":    notPublic,
		"member healthz":       memberHealth(1, true),
		"member healthz, gzip": memberHealth(1, true),
		"readyz":               ready(1),
		"upgrade progress":     progress(true),
		"agent ctrl connect":   {agentOn: 1},
		"agent data connect":   {agentOn: 1},
		"auth":                 me(1),
		"business read":        listed(1),
		"business write":       created(1),
		chainInvariant:         holds,
	},
	stateFollower: {
		"public healthz":    liveOpen(1),
		"member ask":        notPublic,
		"member route path": notPublic,
		// Probes are answered by the member they ask about.
		"member healthz":       memberHealth(1, true),
		"member healthz, gzip": memberHealth(1, true),
		"readyz":               ready(1),
		"upgrade progress":     progress(true),
		// The ctrl lane stays with this member's relay, attached to the
		// leader's hub; the data lane is forwarded to the leader.
		"agent ctrl connect": {agentOn: 2},
		"agent data connect": {agentOn: 2},
		"auth":               me(2),
		"business read":      listed(2),
		"business write":     created(2),
		chainInvariant:       holds,
	},
	stateNoGeneration: closedCells(refusalNoGeneration),
	// The first refusal after the proof runs out names it expired; the
	// admission it closed is then missing.
	stateProofLapsed: closedCells(refusalProofExpired + "|" + refusalProofMissing),
	stateClusterUpgrade: {
		"public healthz":       liveClosed,
		"member healthz":       upgradeRefusal,
		"member healthz, gzip": upgradeRefusal,
		"readyz":               upgradeRefusal,
		"upgrade progress":     progress(false),
		"agent ctrl connect":   upgradeRefusal,
		"agent data connect":   upgradeRefusal,
		"auth":                 upgradeRefusal,
		"business read":        upgradeRefusal,
		"business write":       upgradeRefusal,
		chainInvariant:         holds,
	},
	stateLeaderUnknown: {
		"public healthz":    liveOpen(1),
		"member ask":        notPublic,
		"member route path": notPublic,
		// An observation that went stale says nothing about the cluster, so
		// readiness and the member's answers stay as a follower's (ADR 0106
		// decision 2, kept by ADR 0109): an ordinary slow election does not
		// take every member out of the entry. Business is refused until a
		// leader is observed. The state is the one named exception to the
		// readiness invariant, so it has no invariant cell.
		"member healthz":       memberHealth(1, true),
		"member healthz, gzip": memberHealth(1, true),
		"readyz":               ready(1),
		"upgrade progress":     progress(true),
		"agent ctrl connect":   {agentNowhere: true},
		"agent data connect":   notReady(refusalNoKnownLeader),
		"auth":                 notReady(refusalNoKnownLeader),
		"business read":        notReady(refusalNoKnownLeader),
		"business write":       notReady(refusalNoKnownLeader),
	},
	// The window refuses with proof_expired throughout, never with
	// proof_missing: the generation is kept, nothing is admitted.
	stateProofGrace: closedCells(refusalProofExpired),
	stateLeaderInGrace: {
		"public healthz":       liveOpen(1),
		"member ask":           notPublic,
		"member route path":    notPublic,
		"member healthz":       memberHealth(1, true),
		"member healthz, gzip": memberHealth(1, true),
		"readyz":               ready(1),
		"upgrade progress":     progress(true),
		// The relay holds the agent's connection while the leader's member
		// route refuses to attach it; no hub holds a session.
		"agent ctrl connect": {agentNowhere: true},
		// The leader's member route is up and refuses as its gate does: the
		// follower relays proof_expired, not leader_unreachable.
		"agent data connect": notReady(refusalProofExpired),
		"auth":               notReady(refusalProofExpired),
		"business read":      notReady(refusalProofExpired),
		"business write":     notReady(refusalProofExpired),
	},
	stateForwardUnreachable: {
		// A follower whose route to the leader is down refuses readiness,
		// business and a new agent connection at once with the same code
		// (ADR 0106), so readiness agrees with business.
		"public healthz":     liveOpen(1),
		"readyz":             notReady(refusalLeaderUnreachable),
		"member ask":         notPublic,
		"member route path":  notPublic,
		"agent ctrl connect": notReady(refusalLeaderUnreachable),
		"agent data connect": notReady(refusalLeaderUnreachable),
		"auth":               notReady(refusalLeaderUnreachable),
		"business read":      notReady(refusalLeaderUnreachable),
		"business write":     notReady(refusalLeaderUnreachable),
		chainInvariant:       holds,
	},
}

// chainGap is a state x path pair the table does not assert yet. It names
// the ticket or ADR whose change adds the cell; the expected answer is in
// that change's design, not here, and a gap is never run.
type chainGap struct {
	state, path, ticket string
}

// chainGaps are the pairs open work adds. Beside these, one cell asserts
// less than its ADR will: "agent ctrl connect" with the leader unknown only
// requires that no hub holds the session; ADR 0109 refuses it at once with
// no_known_leader.
//
// In the proof-lapsed state the generation stays installed: the test wires
// no invalidation, so the gate refuses on the proof alone, as it does in the
// moment before a member withdraws its generation.
var chainGaps = []chainGap{
	// ADR 0109: the member's own answers follow its readiness. With the
	// route down, member healthz says business_ready false (with gzip
	// accepted too) and upgrade progress business_open false. GWKS-633
	// refuses readiness and business but leaves both saying open.
	{stateForwardUnreachable, "member healthz", "ADR 0109"},
	{stateForwardUnreachable, "member healthz, gzip", "ADR 0109"},
	{stateForwardUnreachable, "upgrade progress", "ADR 0109"},

	// ADR 0109 decision 4: no /_member/ path is answered on a public
	// listener in any state, so a closed member answers 404 too; today it
	// gives its closed refusal.
	{stateNoGeneration, "member ask", "ADR 0109"},
	{stateNoGeneration, "member route path", "ADR 0109"},
	{stateProofLapsed, "member ask", "ADR 0109"},
	{stateProofLapsed, "member route path", "ADR 0109"},
	{stateClusterUpgrade, "member ask", "ADR 0109"},
	{stateClusterUpgrade, "member route path", "ADR 0109"},

	// ADR 0109 decision 4, as for the other closed states.
	{stateProofGrace, "member ask", "ADR 0109"},
	{stateProofGrace, "member route path", "ADR 0109"},
	// ADR 0109 decision 9: a follower's readiness is its own proof and its
	// route to the leader, both good, while the leader in its grace window
	// refuses what the follower forwards. Decision 3 does not list this
	// exception; the cell stays a gap until the ADR says what readyz answers.
	{stateLeaderInGrace, chainInvariant, "ADR 0109"},

	// ADR 0109 (ADR 0106 decision 2): with the leader unknown readyz stays
	// 200 while business is refused. This is the one intended exception to
	// the invariant; the cell stays a gap for as long as the ADR keeps it.
	{stateLeaderUnknown, chainInvariant, "ADR 0109"},
}

// GWKS-660 (PR #335) adds a second axis, the listener function, rather than
// cells: on an address that does not serve a function, its paths are 404 on
// every member, open or closed, and never forwarded (business /api/ on a
// gateway-only address, /v1 on a console-only one, agent connect without
// agent).
