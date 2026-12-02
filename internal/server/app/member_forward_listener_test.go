//go:build linux && dqlite

package app

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

// listenerFunctionCluster is a three-member forward cluster whose members
// compose their public entry as New does: listenerEntry in front of the
// member route's wrap, with the listener-function check inside the business
// handler as well. Each member also holds an agent relay, as a member with a
// hub does.
func listenerFunctionCluster(t *testing.T) *forwardCluster {
	t.Helper()
	return newForwardClusterWith(t, func(m *forwardMember) {
		m.forward.local = routeByFunction(m.forward.local)
		m.forward.agents = &memberAgentRelay{forward: m.forward, relay: hub.NewAgentRelay(nil, nil, nil),
			remote: func(r *http.Request) string { return r.RemoteAddr }}
	}, 1, 2, 3)
}

// publicAddress serves m's public entry on an address that serves only fns,
// tagged the way connFunctions tags a socket that is not loopback.
func (m *forwardMember) publicAddress(t *testing.T, fns ...string) string {
	t.Helper()
	local := m.forward.local
	server := httptest.NewUnstartedServer(listenerEntry(local, m.forward.wrap(local)))
	server.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		return context.WithValue(ctx, listenerFunctionsKey{}, fns)
	}
	server.Start()
	t.Cleanup(server.Close)
	return server.URL
}

// TestAListenerServesOnlyItsFunctionsOnEveryMember: whether a path is served
// on an address is decided by the member that accepted the connection,
// before it forwards or relays anything. A member that does not lead answers
// a path its address does not serve exactly as the leader does, and the
// leader never sees the request.
//
//	GPUWORKS_TEST_STRICT=1 GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite -run TestAListenerServesOnlyItsFunctionsOnEveryMember ./internal/server/app/
func TestAListenerServesOnlyItsFunctionsOnEveryMember(t *testing.T) {
	c := listenerFunctionCluster(t)
	c.lead(2)
	follower, leader := c.members[1], c.members[2]
	gatewayOnly := map[uint64]string{1: follower.publicAddress(t, serverconfig.FunctionGateway), 2: leader.publicAddress(t, serverconfig.FunctionGateway)}
	consoleOnly := map[uint64]string{1: follower.publicAddress(t, serverconfig.FunctionConsole), 2: leader.publicAddress(t, serverconfig.FunctionConsole)}

	for _, tc := range []struct {
		name  string
		addrs map[uint64]string
		path  string
	}{
		{name: "management API on a gateway-only address", addrs: gatewayOnly, path: "/api/v1/nodes"},
		{name: "gateway on a console-only address", addrs: consoleOnly, path: "/v1/models"},
		{name: "agent connect on a gateway-only address", addrs: gatewayOnly, path: agentConnectPath},
		{name: "agent connect on a console-only address", addrs: consoleOnly, path: agentConnectPath + "?lane=" + proto.LaneCtrl},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leaderStatus, leaderBody, _ := forwardGet(t, tc.addrs[2]+tc.path)
			if leaderStatus != http.StatusNotFound {
				t.Fatalf("leader answered %s with %d %q, want 404", tc.path, leaderStatus, leaderBody)
			}
			status, body, header := forwardGet(t, tc.addrs[1]+tc.path)
			if status != leaderStatus || body != leaderBody {
				t.Fatalf("follower answered %s with %d %q (served by %q), want the leader's %d %q",
					tc.path, status, body, header.Get("X-Served-By"), leaderStatus, leaderBody)
			}
		})
	}

	// What an address does serve still reaches the leader from a follower.
	for _, tc := range []struct{ addr, path string }{
		{gatewayOnly[1], "/v1/models"},
		{consoleOnly[1], "/api/v1/nodes"},
	} {
		if status, body, header := forwardGet(t, tc.addr+tc.path); status != http.StatusOK || header.Get("X-Served-By") != "2" || !strings.HasPrefix(body, "member=2 ") {
			t.Fatalf("follower did not forward %s it serves: %d %q", tc.path, status, body)
		}
	}
}

// TestAClosedMemberServesOnlyItsAddressFunctions: a member whose business is
// closed answers a path its address does not serve with the same 404 as an
// open member, not with the closed business's refusal.
//
//	GPUWORKS_TEST_STRICT=1 GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite -run TestAClosedMemberServesOnlyItsAddressFunctions ./internal/server/app/
func TestAClosedMemberServesOnlyItsAddressFunctions(t *testing.T) {
	closed := newWaitingClosedMemberApp(&memberRuntime{member: closedMember{cfg: Config{}}}, nil)
	ask := func(path string, fns ...string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(context.WithValue(req.Context(), listenerFunctionsKey{}, fns))
		rec := httptest.NewRecorder()
		closed.http.Handler.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	open := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil)
	routeByFunction(http.NotFoundHandler()).ServeHTTP(open, req.WithContext(context.WithValue(req.Context(), listenerFunctionsKey{}, []string{serverconfig.FunctionGateway})))
	if status, body := ask("/api/v1/nodes", serverconfig.FunctionGateway); status != http.StatusNotFound || body != open.Body.String() {
		t.Fatalf("closed member on a gateway-only address = %d %q, want an open member's %d %q", status, body, open.Code, open.Body.String())
	}
	// A path the address serves still meets the closed business.
	if status, body := ask("/api/v1/nodes", serverconfig.FunctionConsole); status != http.StatusServiceUnavailable {
		t.Fatalf("closed member on a console address = %d %q, want its 503 refusal", status, body)
	}
}
