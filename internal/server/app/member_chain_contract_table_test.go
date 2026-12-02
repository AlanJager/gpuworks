//go:build linux && dqlite

package app

import "net/http"

// This file is the one table of what a cluster member's public listener
// answers: every member state against every class of path. The driver is
// member_chain_contract_test.go; it serves each state through the real chain
// and checks each cell, and then the readiness invariant of the state.
//
// The table holds only cells the code meets, each asserted unconditionally.
// The cells open tickets will add are listed in the comment at the end of
// this file; each fixing change adds its own, failing before its fix.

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
	// agent's own connection code (agentServed), or by the handshake's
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
)

var chainStates = []string{stateLeader, stateFollower, stateNoGeneration, stateProofLapsed, stateClusterUpgrade, stateLeaderUnknown, stateForwardUnreachable}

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
	notReady = func(refusal string) chainWant {
		return chainWant{status: http.StatusServiceUnavailable, refusal: refusal, noStore: true, body: "member business service is not ready\n"}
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
		"member ask":           refused,
		"member route path":    refused,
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
		"public healthz":     liveOpen(1),
		"member ask":         notPublic,
		"member route path":  notPublic,
		"member healthz":     memberHealth(1, true),
		"readyz":             ready(1),
		"upgrade progress":   progress(true),
		"agent ctrl connect": {agentOn: 1},
		"agent data connect": {agentOn: 1},
		"auth":               me(1),
		"business read":      listed(1),
		"business write":     created(1),
		chainInvariant:       holds,
	},
	stateFollower: {
		"public healthz":    liveOpen(1),
		"member ask":        notPublic,
		"member route path": notPublic,
		// Probes are answered by the member they ask about.
		"member healthz":   memberHealth(1, true),
		"readyz":           ready(1),
		"upgrade progress": progress(true),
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
		"member ask":           upgradeRefusal,
		"member route path":    upgradeRefusal,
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
		"member healthz":     memberHealth(1, true),
		"readyz":             ready(1),
		"upgrade progress":   progress(true),
		"agent ctrl connect": {agentNowhere: true},
		"agent data connect": notReady(refusalNoKnownLeader),
		"auth":               notReady(refusalNoKnownLeader),
		"business read":      notReady(refusalNoKnownLeader),
		"business write":     notReady(refusalNoKnownLeader),
	},
	stateForwardUnreachable: {
		"public healthz":     liveOpen(1),
		"member ask":         notPublic,
		"member route path":  notPublic,
		"agent ctrl connect": {agentNowhere: true},
		"agent data connect": notReady(refusalLeaderUnreachable),
		"auth":               notReady(refusalLeaderUnreachable),
		"business read":      notReady(refusalLeaderUnreachable),
		"business write":     notReady(refusalLeaderUnreachable),
	},
}

// Cells open tickets will add, each in the change that fixes it, failing on
// the code before that change. This list is documentation; nothing reads it.
//
//   - GWKS-633 (ADR 0106), route unreachable: "member healthz"
//     memberHealth(1, false), "readyz" notReady(refusalLeaderUnreachable),
//     "upgrade progress" progress(false), and the invariant cell. Its change
//     also refuses a new ctrl connect with leader_unreachable, which
//     tightens that state's "agent ctrl connect" cell.
//   - ADR 0109 (member serving state), leader unknown: "agent ctrl connect"
//     becomes notReady(refusalNoKnownLeader), refused at once rather than
//     held by the relay.
//   - GWKS-659, "member healthz, gzip": memberHealth(1, true) in leader,
//     follower and leader unknown; memberHealth(1, false) in route
//     unreachable, which needs GWKS-633 as well. Today the member answers
//     are lost when the router compresses the body.
//   - GWKS-660 (PR #335), the listener function axis: on an address that
//     does not serve a function, its paths are 404 on every member, open or
//     closed, and never forwarded (business /api/ on a gateway-only address,
//     /v1 on a console-only one, agent connect without agent).
