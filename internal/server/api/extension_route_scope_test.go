package api

import (
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestExtensionRoutesOfTenantScope|TestAHiddenFeature' ./internal/server/api/

// scopeRig mounts the compiled extension acme and the plugin acme_fake,
// each with a member and an administrator route of tenant scope, a platform
// route and a tenant route behind the hidden feature acme.hidden, with
// sessions of tenant 2's administrator carol and member dave.
type scopeRig struct {
	*dynamicRig
	ext         *countingExtension
	carol, dave string
}

func newScopeRig(t *testing.T) *scopeRig {
	t.Helper()
	ext := &countingExtension{name: "acme", routes: []RouteSpec{
		{Method: http.MethodGet, Pattern: "/x/acme/mine", Action: "acme.read", Community: true, Scope: RouteScopeTenant},
		{Method: http.MethodPost, Pattern: "/x/acme/mine", Access: AccessAdmin, Action: "acme.manage", Community: true, Scope: RouteScopeTenant},
		{Method: http.MethodPost, Pattern: "/x/acme/console", Access: AccessAdminSession, Action: "acme.console", Community: true, Scope: RouteScopeTenant},
		{Method: http.MethodGet, Pattern: "/x/acme/fleet", Action: "acme.fleet", Community: true},
		{Method: http.MethodGet, Pattern: "/x/acme/secret", Action: "acme.secret", Feature: "acme.hidden"},
		{Method: http.MethodGet, Pattern: "/x/acme/secret-mine", Action: "acme.secret_mine", Feature: "acme.hidden", Scope: RouteScopeTenant},
	}}
	tenant := func(r *DynamicRoute) { r.Scope = RouteScopeTenant }
	rig := newDynamicRig(t, []DynamicRoute{
		dynRoute(http.MethodGet, "/mine", DynamicMember, tenant, func(r *DynamicRoute) { r.Action = "acme_fake.read" }),
		dynRoute(http.MethodPost, "/mine", DynamicAdmin, tenant, func(r *DynamicRoute) { r.Action = "acme_fake.manage" }),
		dynRoute(http.MethodPost, "/console", DynamicAdminSession, tenant, func(r *DynamicRoute) { r.Action = "acme_fake.console" }),
		dynRoute(http.MethodGet, "/fleet", DynamicMember, func(r *DynamicRoute) { r.Action = "acme_fake.fleet" }),
		dynRoute(http.MethodGet, "/secret", DynamicMember, func(r *DynamicRoute) { r.Action = "acme_fake.secret"; r.Feature = "acme.hidden" }),
		dynRoute(http.MethodGet, "/secret-mine", DynamicAdmin, tenant, func(r *DynamicRoute) { r.Action = "acme_fake.secret_mine"; r.Feature = "acme.hidden" }),
	}, func(d *Deps) { d.Extensions.Extensions = []Extension{ext} })
	rig.src.set(map[featuregate.Key]featuregate.Availability{"acme.backup": {Access: featuregate.Full}, "acme.hidden": {Access: featuregate.Hidden}})
	return &scopeRig{dynamicRig: rig, ext: ext,
		carol: secondTenantSession(t, rig.st, rig.signer, "carol", auth.RoleAdmin),
		dave:  secondTenantSession(t, rig.st, rig.signer, "dave", "user")}
}

// A route of tenant scope answers an account of any tenant within its level
// (ADR 0101 decision 7): tenant 2's administrator reaches the member and
// administrator routes of a compiled module and a plugin, its member the
// member routes, and the member is refused an administrator's route only
// for the level, ADMINISTRATOR_REQUIRED, as a member of the default tenant
// is. A route that declares no scope is still platform scope, 403
// ACTION_NOT_ALLOWED to both. The default tenant's answers are unchanged.
func TestExtensionRoutesOfTenantScopeAnswerEveryTenant(t *testing.T) {
	rig := newScopeRig(t)
	for _, tc := range []struct {
		who, bearer, method, path string
		want                      int
		code                      string
	}{
		{"tenant 2 admin", rig.carol, http.MethodGet, "/api/v1/x/acme/mine", http.StatusNoContent, ""},
		{"tenant 2 admin", rig.carol, http.MethodPost, "/api/v1/x/acme/mine", http.StatusNoContent, ""},
		{"tenant 2 admin", rig.carol, http.MethodPost, "/api/v1/x/acme/console", http.StatusNoContent, ""},
		{"tenant 2 admin", rig.carol, http.MethodGet, "/api/v1/x/acme_fake/mine", http.StatusOK, ""},
		{"tenant 2 admin", rig.carol, http.MethodPost, "/api/v1/x/acme_fake/mine", http.StatusOK, ""},
		{"tenant 2 admin", rig.carol, http.MethodPost, "/api/v1/x/acme_fake/console", http.StatusOK, ""},
		{"tenant 2 member", rig.dave, http.MethodGet, "/api/v1/x/acme/mine", http.StatusNoContent, ""},
		{"tenant 2 member", rig.dave, http.MethodGet, "/api/v1/x/acme_fake/mine", http.StatusOK, ""},
		{"tenant 2 member", rig.dave, http.MethodPost, "/api/v1/x/acme/mine", http.StatusForbidden, ErrorAdministratorRequired},
		{"tenant 2 member", rig.dave, http.MethodPost, "/api/v1/x/acme_fake/mine", http.StatusForbidden, ErrorAdministratorRequired},
		{"tenant 2 admin", rig.carol, http.MethodGet, "/api/v1/x/acme/fleet", http.StatusForbidden, ErrorActionNotAllowed},
		{"tenant 2 member", rig.dave, http.MethodGet, "/api/v1/x/acme_fake/fleet", http.StatusForbidden, ErrorActionNotAllowed},
		{"default member", rig.member, http.MethodGet, "/api/v1/x/acme/mine", http.StatusNoContent, ""},
		{"default member", rig.member, http.MethodGet, "/api/v1/x/acme_fake/fleet", http.StatusOK, ""},
		{"default member", rig.member, http.MethodPost, "/api/v1/x/acme/mine", http.StatusForbidden, ErrorAdministratorRequired},
		{"default member", rig.member, http.MethodPost, "/api/v1/x/acme_fake/mine", http.StatusForbidden, ErrorAdministratorRequired},
		{"default admin", rig.session, http.MethodPost, "/api/v1/x/acme/mine", http.StatusNoContent, ""},
		{"default admin", rig.session, http.MethodGet, "/api/v1/x/acme/fleet", http.StatusNoContent, ""},
		{"default admin", rig.session, http.MethodPost, "/api/v1/x/acme_fake/mine", http.StatusOK, ""},
	} {
		handled, called := rig.ext.calls.Load(), rig.dyn.calls.Load()
		rec := rig.do(tc.bearer, tc.method, tc.path, "{}")
		if rec.Code != tc.want {
			t.Fatalf("%s %s %s = %d %s, want %d", tc.who, tc.method, tc.path, rec.Code, rec.Body, tc.want)
		}
		if tc.code == "" {
			continue
		}
		if code, _ := refusalOf(t, rec); code != tc.code {
			t.Fatalf("%s %s %s = %s, want %s", tc.who, tc.method, tc.path, rec.Body, tc.code)
		}
		if rig.ext.calls.Load() != handled || rig.dyn.calls.Load() != called {
			t.Fatalf("%s %s %s was refused but reached the handler or the plugin", tc.who, tc.method, tc.path)
		}
	}
	code, params := refusalOf(t, rig.do(rig.carol, http.MethodGet, "/api/v1/x/acme_fake/fleet", ""))
	if code != ErrorActionNotAllowed || params["action"] != "acme_fake.fleet" || params["extension"] != "acme_fake" {
		t.Fatalf("platform plugin route to tenant 2 = %s %v, want ACTION_NOT_ALLOWED naming acme_fake.fleet", code, params)
	}
}

// A hidden feature answers 404 before any 403 an action earns (ADR 0101
// decision 7, ADR 0081 decision 6): tenant 2's callers, who lack the scope
// of a platform route, get the feature's 404 on its routes, compiled and
// plugin, and not ACTION_NOT_ALLOWED, which would tell them the feature
// exists. Only a refusal for the level alone stays ahead of the gate, where
// the administrator check always stood: a member of either tenant gets
// ADMINISTRATOR_REQUIRED on a hidden administrator's route of tenant scope.
func TestAHiddenFeatureAnswersNotFoundBeforeTheScope(t *testing.T) {
	rig := newScopeRig(t)
	for _, tc := range []struct {
		who, bearer, path string
		want              int
		code              string
	}{
		{"tenant 2 admin", rig.carol, "/api/v1/x/acme/secret", http.StatusNotFound, ""},
		{"tenant 2 member", rig.dave, "/api/v1/x/acme/secret", http.StatusNotFound, ""},
		{"tenant 2 admin", rig.carol, "/api/v1/x/acme_fake/secret", http.StatusNotFound, ""},
		{"tenant 2 member", rig.dave, "/api/v1/x/acme_fake/secret", http.StatusNotFound, ""},
		{"tenant 2 admin", rig.carol, "/api/v1/x/acme/secret-mine", http.StatusNotFound, ""},
		{"tenant 2 admin", rig.carol, "/api/v1/x/acme_fake/secret-mine", http.StatusNotFound, ""},
		{"default member", rig.member, "/api/v1/x/acme/secret", http.StatusNotFound, ""},
		{"tenant 2 member", rig.dave, "/api/v1/x/acme_fake/secret-mine", http.StatusForbidden, ErrorAdministratorRequired},
		{"default member", rig.member, "/api/v1/x/acme_fake/secret-mine", http.StatusForbidden, ErrorAdministratorRequired},
	} {
		rec := rig.do(tc.bearer, http.MethodGet, tc.path, "")
		if rec.Code != tc.want {
			t.Fatalf("%s GET %s = %d %s, want %d", tc.who, tc.path, rec.Code, rec.Body, tc.want)
		}
		if tc.code != "" {
			if code, _ := refusalOf(t, rec); code != tc.code {
				t.Fatalf("%s GET %s = %s, want %s", tc.who, tc.path, rec.Body, tc.code)
			}
		}
	}
	if rig.ext.calls.Load() != 0 || rig.dyn.calls.Load() != 0 {
		t.Fatal("a route behind the hidden feature reached its handler or plugin")
	}
}
