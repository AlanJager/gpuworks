package batch

import (
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// Every /v1 batch route names a member's action (ADR 0101 decision 2), and
// the action list has no route the handler does not serve.
func TestV1RoutesNameAMembersAction(t *testing.T) {
	for _, route := range V1Routes {
		a, ok := V1RouteActions[route]
		if !ok {
			t.Errorf("%s names no action", route)
			continue
		}
		if a.Level() != auth.LevelMember || a.Scope() != auth.ScopeTenant {
			t.Errorf("%s names %s, a %v %v action", route, a, a.Scope(), a.Level())
		}
		method, _, _ := strings.Cut(route, " ")
		want := auth.ActionBatchesRead
		if method != http.MethodGet {
			want = auth.ActionBatchesSubmit
		}
		if a != want {
			t.Errorf("%s names %s, want %s", route, a, want)
		}
	}
	if len(V1RouteActions) != len(V1Routes) {
		t.Errorf("%d route actions for %d routes", len(V1RouteActions), len(V1Routes))
	}
}
