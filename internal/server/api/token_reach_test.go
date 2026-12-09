package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/aihelper"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The console manifest's actions are what the caller is offered, so a
// platform token's are cut to its scope: for every core action that has a
// core write route, the token is offered it exactly when the token rule
// (tokenAllows on routeEffect) lets each of its routes through; a login
// session is offered all of them.
//
// Scope: only actions with a core write route are checked. An action with
// none (its writes are /v1 batch routes, an extension's routes, a second
// action inside a handler, or a GET that acts, as the web terminal) is
// judged a read by actionEffect today; whether that is right is GWKS-1021,
// so this test neither asserts nor blesses their answer.
func TestConsoleManifestActionsStayWithinTheTokensScope(t *testing.T) {
	rig := newTokenRig(t)
	manifestActions := func(bearer string) []string {
		t.Helper()
		rec := rig.do(bearer, http.MethodGet, "/api/v1/console/manifest", "")
		var body struct {
			Actions []string `json:"actions"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("manifest = %d %s", rec.Code, rec.Body)
		}
		return body.Actions
	}
	writeRoutes := map[string][]string{}
	for key, act := range coreRouteActions {
		method, pattern, _ := strings.Cut(key, " ")
		if method != "*" && method != http.MethodGet && method != http.MethodHead {
			writeRoutes[act.Name()] = append(writeRoutes[act.Name()], method+" "+pattern)
		}
	}
	session := manifestActions(rig.session)
	for name := range writeRoutes {
		if !slices.Contains(session, name) {
			t.Fatalf("an administrator's session is not offered %s: %v", name, session)
		}
	}
	for _, scope := range []string{store.PlatformTokenRead, store.PlatformTokenRecoverable, store.PlatformTokenWrite} {
		token := &store.PlatformToken{Scope: scope}
		got := manifestActions(rig.mint(scope))
		offered := 0
		for name, routes := range writeRoutes {
			passes := true
			for _, route := range routes {
				method, pattern, _ := strings.Cut(route, " ")
				passes = passes && tokenAllows(token, routeEffect(method, pattern, nil))
			}
			if slices.Contains(got, name) != passes {
				t.Errorf("%s token: %s offered=%t, but the token rule passes every route of it=%t", scope, name, !passes, passes)
			}
			if passes {
				offered++
			}
		}
		if (scope == store.PlatformTokenWrite) != (offered == len(writeRoutes)) {
			t.Errorf("%s token is offered %d of %d actions with a write route", scope, offered, len(writeRoutes))
		}
	}
}

// offerExtension's every route answers, for each action the extension's
// routes take, whether the caller is offered it (auth.ClaimsFrom, then
// OffersExtension): what an extension's DTO action fields project.
type offerExtension struct{ routes []RouteSpec }

func (offerExtension) Name() string { return "acme" }
func (o offerExtension) Routes(m Mounter) {
	for _, spec := range o.routes {
		m.Handle(spec, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, _ := auth.ClaimsFrom(r.Context())
			offers := map[string]bool{}
			for _, s := range o.routes {
				offers[s.Action] = claims.OffersExtension("acme", s.Action)
			}
			writeJSON(w, http.StatusOK, offers)
		}))
	}
}

// An extension's handler is offered an action of its namespace only when
// the request's token may make every route of that action: the projection
// and the token rule agree route by route. Every non-GET extension route is
// irreversible to the token rule (routeEffect: no extension route is
// listed), so a read or recoverable token is offered the extension's reads
// only, a write token and a login session everything.
func TestExtensionOffersAgreeWithTheTokenRuleRouteByRoute(t *testing.T) {
	routes := []RouteSpec{
		{Method: http.MethodGet, Pattern: "/x/acme/things", Action: "acme.read", Community: true},
		{Method: http.MethodPut, Pattern: "/x/acme/things", Action: "acme.set", Community: true},
		{Method: http.MethodGet, Pattern: "/x/acme/settings", Action: "acme.settings", Access: AccessAdmin, Community: true},
		{Method: http.MethodPost, Pattern: "/x/acme/settings", Action: "acme.settings_set", Access: AccessAdmin, Community: true},
		{Method: http.MethodDelete, Pattern: "/x/acme/things/{id}", Action: "acme.delete", Access: AccessAdmin, Community: true},
		// One action on a read and a write route: offered only where the
		// write is.
		{Method: http.MethodGet, Pattern: "/x/acme/mixed", Action: "acme.mixed", Community: true},
		{Method: http.MethodPatch, Pattern: "/x/acme/mixed", Action: "acme.mixed", Community: true},
	}
	rig := newTokenRig(t, func(d *Deps) {
		d.Extensions = ExtensionDeps{Extensions: []Extension{offerExtension{routes: routes}}}
	})
	callers := map[string]string{"session": rig.session}
	for _, scope := range []string{store.PlatformTokenRead, store.PlatformTokenRecoverable, store.PlatformTokenWrite} {
		callers[scope] = rig.mint(scope)
	}
	for caller, bearer := range callers {
		rec := rig.do(bearer, http.MethodGet, "/api/v1/x/acme/things", "")
		var offers map[string]bool
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &offers) != nil {
			t.Fatalf("%s: GET things = %d %s", caller, rec.Code, rec.Body)
		}
		// What the token rule does with each route of each action.
		passes := map[string]bool{}
		for _, spec := range routes {
			path := strings.Replace("/api/v1"+spec.Pattern, "{id}", "7", 1)
			rec := rig.do(bearer, spec.Method, path, "")
			refused := rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), `"code":"PLATFORM_TOKEN_`)
			if ok, seen := passes[spec.Action]; !seen || ok {
				passes[spec.Action] = !refused
			}
		}
		for act, pass := range passes {
			if offers[act] != pass {
				t.Errorf("%s: %s offered=%t, but the token rule passes every route of it=%t", caller, act, offers[act], pass)
			}
		}
		wantWrites := caller == "session" || caller == store.PlatformTokenWrite
		if !offers["acme.read"] || offers["acme.set"] != wantWrites || offers["acme.mixed"] != wantWrites {
			t.Errorf("%s: offers %v, want reads and writes=%t", caller, offers, wantWrites)
		}
	}
}

// Every core action a token is offered is one the token rule lets through
// on each of the action's routes, for each scope: Offers never shows a
// button whose request the token would be refused.
func TestCoreOffersNeverExceedTheTokenRule(t *testing.T) {
	for _, scope := range []string{store.PlatformTokenRead, store.PlatformTokenRecoverable, store.PlatformTokenWrite} {
		token := &store.PlatformToken{Scope: scope}
		claims := auth.Claims{Role: auth.RoleAdmin, Reach: newTokenReach(token, nil)}
		for key, act := range coreRouteActions {
			method, pattern, _ := strings.Cut(key, " ")
			if method == "*" || !claims.Offers(act) {
				continue
			}
			if e := routeEffect(method, pattern, nil); !tokenAllows(token, e) {
				t.Errorf("%s token is offered %s, but %s is %s", scope, act.Name(), key, e)
			}
		}
	}
}

// An extension action no mounted route takes (a dynamic plugin's, or a
// misspelled name) is irreversible to the reach, as an unlisted route is to
// the token rule: a read or recoverable token is never offered it, a write
// token and a login session are - even when the map knows the extension's
// other actions as reads.
func TestAnExtensionActionNoRouteTakesIsNotOfferedToANarrowToken(t *testing.T) {
	known := map[string]aihelper.Effect{extensionActionKey("acme", "acme.read"): effectRead}
	for _, tc := range []struct {
		caller string
		reach  auth.ActionReach
		want   bool
	}{
		{"read token", newTokenReach(&store.PlatformToken{Scope: store.PlatformTokenRead}, known), false},
		{"recoverable token", newTokenReach(&store.PlatformToken{Scope: store.PlatformTokenRecoverable}, known), false},
		{"write token", newTokenReach(&store.PlatformToken{Scope: store.PlatformTokenWrite}, known), true},
		{"session", nil, true},
	} {
		claims := auth.Claims{Role: auth.RoleAdmin, Reach: tc.reach}
		if got := claims.OffersExtension("acme", "acme.unmounted"); got != tc.want {
			t.Errorf("%s: an action no route takes offered=%t, want %t", tc.caller, got, tc.want)
		}
		if !claims.OffersExtension("acme", "acme.read") {
			t.Errorf("%s: a mounted read is not offered", tc.caller)
		}
	}
}
