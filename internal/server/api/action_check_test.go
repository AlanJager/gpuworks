package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// requestAs is a request whose identity managementAuth resolved as claims.
func requestAs(method string, claims auth.Claims) *http.Request {
	r := httptest.NewRequest(method, "/api/v1/x", nil)
	return r.WithContext(context.WithValue(r.Context(), identityKey{}, identity{claims: claims}))
}

func refusalOf(t *testing.T, rec *httptest.ResponseRecorder) (string, map[string]any) {
	t.Helper()
	var body struct {
		Code   string         `json:"code"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body, err)
	}
	return body.Code, body.Params
}

// A route's check answers each caller of ADR 0101 decision 3 by the role
// ceiling. A missing level keeps today's ADMINISTRATOR_REQUIRED; an action
// outside another tenant's scope is ACTION_NOT_ALLOWED naming the action.
// No request reaches a non-default tenant yet (a session of another
// tenant's account is not found until ADR 0094 step 3), so the identity is
// given here as managementAuth would give it.
func TestRouteCheckAnswersEveryCallerByTheCeiling(t *testing.T) {
	served := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, tc := range []struct {
		caller string
		claims auth.Claims
		act    auth.Action
		status int
		code   string
	}{
		{"platform administrator", auth.Claims{Role: "admin", TenantID: auth.DefaultTenantID}, auth.ActionNodesTerminal, http.StatusNoContent, ""},
		{"default member, platform member's action", auth.Claims{Role: "user", TenantID: auth.DefaultTenantID}, auth.ActionNodesUpdate, http.StatusNoContent, ""},
		{"default member, administrator's action", auth.Claims{Role: "user", TenantID: auth.DefaultTenantID}, auth.ActionNodesTerminal, http.StatusForbidden, ErrorAdministratorRequired},
		{"tenant administrator, tenant action", auth.Claims{Role: "admin", TenantID: 2}, auth.ActionUsersManage, http.StatusNoContent, ""},
		{"tenant administrator, catalog read", auth.Claims{Role: "admin", TenantID: 2}, auth.ActionModelsRead, http.StatusNoContent, ""},
		{"tenant administrator, platform action", auth.Claims{Role: "admin", TenantID: 2}, auth.ActionNodesRead, http.StatusForbidden, ErrorActionNotAllowed},
		{"tenant member, tenant member's action", auth.Claims{Role: "user", TenantID: 2}, auth.ActionDeploymentsCreate, http.StatusNoContent, ""},
		{"tenant member, tenant administrator's action", auth.Claims{Role: "user", TenantID: 2}, auth.ActionUsersRead, http.StatusForbidden, ErrorAdministratorRequired},
		{"tenant member, platform administrator's action", auth.Claims{Role: "user", TenantID: 2}, auth.ActionServerUpgrade, http.StatusForbidden, ErrorActionNotAllowed},
	} {
		rec := httptest.NewRecorder()
		actionGuard(tc.act, served).ServeHTTP(rec, requestAs(http.MethodGet, tc.claims))
		if rec.Code != tc.status {
			t.Errorf("%s, %s: %d %s, want %d", tc.caller, tc.act, rec.Code, rec.Body, tc.status)
			continue
		}
		if tc.code == "" {
			continue
		}
		code, params := refusalOf(t, rec)
		if code != tc.code {
			t.Errorf("%s, %s: code %s, want %s", tc.caller, tc.act, code, tc.code)
		}
		if tc.code == ErrorActionNotAllowed && (len(params) != 1 || params["action"] != tc.act.Name()) {
			t.Errorf("%s, %s: params %v, want the action alone", tc.caller, tc.act, params)
		}
	}
}

// Without the identity managementAuth resolves, a route's check lets
// nothing through.
func TestRouteCheckWithoutAnIdentityIsUnauthenticated(t *testing.T) {
	rec := httptest.NewRecorder()
	actionGuard(auth.ActionDeploymentsRead, http.NotFoundHandler()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/deployments", nil))
	if code, _ := refusalOf(t, rec); rec.Code != http.StatusUnauthorized || code != ErrorAuthenticationRequired {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// An extension's refusal names the extension as well as the action.
func TestActionNotAllowedNamesTheExtension(t *testing.T) {
	rec := httptest.NewRecorder()
	refusal := actionNotAllowed("acme.jobs_create", "acme")
	ceilingGuard(auth.ScopePlatform, auth.LevelAdmin, func(*http.Request) error { return refusal }, http.NotFoundHandler()).
		ServeHTTP(rec, requestAs(http.MethodPost, auth.Claims{Role: "admin", TenantID: 2}))
	code, params := refusalOf(t, rec)
	if rec.Code != http.StatusForbidden || code != ErrorActionNotAllowed || params["action"] != "acme.jobs_create" || params["extension"] != "acme" || len(params) != 2 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// Letting a request through costs the check no allocation.
func TestRouteCheckAllowsWithoutAllocating(t *testing.T) {
	served := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	guard := actionGuard(auth.ActionDeploymentsCreate, served)
	req := requestAs(http.MethodPost, auth.Claims{Role: "user", TenantID: auth.DefaultTenantID})
	var w http.ResponseWriter = httptest.NewRecorder()
	if n := testing.AllocsPerRun(100, func() { guard.ServeHTTP(w, req) }); n != 0 {
		t.Fatalf("the allowed path allocates %v times", n)
	}
}

// A route on neither list is refused when the router is built.
func TestARouteWithoutAnActionIsRefusedAtBuild(t *testing.T) {
	defer func() {
		if p := recover(); p == nil || !strings.Contains(p.(string), "GET /api/v1/no-such-route names no action") {
			t.Fatalf("panic %v", p)
		}
	}()
	withRouteAction(http.MethodGet, "/api/v1/no-such-route", http.NotFoundHandler())
}
