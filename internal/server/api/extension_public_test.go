package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A public extension route answers without a session, follows its feature,
// and is limited per client address: a burst of 30, then 429 with
// Retry-After; another address has its own bucket.
func TestPublicExtensionRoutesNeedNoSessionAndAreLimitedPerAddress(t *testing.T) {
	src := &switchSource{}
	src.set(map[featuregate.Key]featuregate.Availability{"fake.things": {Access: featuregate.Full}})
	gate := mustGate(t, src, featuregate.Feature{Key: "fake.things"})
	h := Router(Deps{Extensions: ExtensionDeps{Features: gate, Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
		{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Feature: "fake.things"},
	}}}}})
	call := func(ip string) *http.Request {
		req := httptestRequest(http.MethodGet, "/api/v1/x/fake/start", "")
		req.RemoteAddr = ip + ":1234"
		return req
	}
	rec := serve(h, call("198.51.100.7"))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"claims":false`) {
		t.Fatalf("anonymous call = %d %s, want 200 without claims", rec.Code, rec.Body)
	}
	for i := 1; i < 30; i++ {
		if rec := serve(h, call("198.51.100.7")); rec.Code != http.StatusOK {
			t.Fatalf("call %d within the burst = %d", i+1, rec.Code)
		}
	}
	rec = serve(h, call("198.51.100.7"))
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "TOO_MANY_REQUESTS") {
		t.Fatalf("call past the burst = %d %q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body)
	}
	if rec := serve(h, call("203.0.113.9")); rec.Code != http.StatusOK {
		t.Fatalf("another address = %d", rec.Code)
	}
	src.set(map[featuregate.Key]featuregate.Availability{"fake.things": {Access: featuregate.Hidden}})
	if rec := serve(h, call("203.0.113.10")); rec.Code != http.StatusNotFound {
		t.Fatalf("hidden feature = %d, want 404", rec.Code)
	}
}

// fakeRedeemer answers every redemption with user and err (no user and
// ErrSignInTicketInvalid by default) and records the source and handle it was
// asked with.
type fakeRedeemer struct {
	user   *store.User
	err    error
	source *string
	handle *string
}

func (f fakeRedeemer) RedeemSignInTicket(_, source, handle string) (*store.User, error) {
	if f.source != nil {
		*f.source, *f.handle = source, handle
	}
	if f.user == nil && f.err == nil {
		return nil, store.ErrSignInTicketInvalid
	}
	return f.user, f.err
}
func (fakeRedeemer) BindingKey() []byte { return []byte("k") }
func (fakeRedeemer) RefusalKey() []byte { return []byte("r") }

// A sign-in entry must start at one of its module's public GET routes, and
// entries need a redeemer.
func TestSignInEntriesMustStartAtAPublicGet(t *testing.T) {
	gate := mustGate(t, nil, featuregate.Feature{Key: "fake.things"})
	routes := []RouteSpec{
		{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Community: true},
		{Method: http.MethodGet, Pattern: "/x/fake/admin", Access: AccessAdmin, Community: true},
	}
	ext := []Extension{fakeExtension{name: "fake", routes: routes}}
	for _, tc := range []struct {
		name  string
		entry SignInOption
		red   SignInRedeemer
		want  string
	}{
		{"not public", SignInOption{Source: "acme", Start: "/x/fake/admin", Module: "fake"}, fakeRedeemer{}, "not one of its AccessPublic GET routes"},
		{"no route", SignInOption{Source: "acme", Start: "/x/fake/none", Module: "fake"}, fakeRedeemer{}, "not one of its AccessPublic GET routes"},
		{"no redeemer", SignInOption{Source: "acme", Start: "/x/fake/start", Module: "fake"}, nil, "without an account redeemer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := routerPanic(Deps{Extensions: ExtensionDeps{Extensions: ext, Features: gate, SignIns: []SignInOption{tc.entry}, Accounts: tc.red}})
			if !strings.Contains(got, tc.want) {
				t.Fatalf("panic = %q, want %q", got, tc.want)
			}
		})
	}
}

// Without a binding cookie a completion is refused on the sign-in page, and
// a start for a source nobody offers is 404 with a code, never a redirect.
func TestSignInRefusalsAreCodesAndNeverRedirectElsewhere(t *testing.T) {
	gate := mustGate(t, nil, featuregate.Feature{Key: "fake.things"})
	h := Router(Deps{Extensions: ExtensionDeps{Features: gate, Accounts: fakeRedeemer{},
		Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Community: true}}}},
		SignIns: []SignInOption{{Source: "acme", Label: "Acme", Start: "/x/fake/start", Module: "fake"}}}})

	rec := serve(h, httptestRequest(http.MethodGet, "/api/v1/auth/sign-in/start?source=//evil.example.com", ""))
	if rec.Code != http.StatusNotFound || rec.Header().Get("Location") != "" ||
		strings.TrimSpace(rec.Body.String()) != `{"code":"IDENTITY_SOURCE_UNAVAILABLE","error":"no sign-in through this identity source is available","params":{"source":"//evil.example.com"}}` {
		t.Fatalf("unknown source = %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	rec = serve(h, httptestRequest(http.MethodGet, "/api/v1/auth/sign-in/start?source=acme", ""))
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusFound || !strings.HasPrefix(loc, "/api/v1/x/fake/start?handle=") || len(strings.TrimPrefix(loc, "/api/v1/x/fake/start?handle=")) != 64 {
		t.Fatalf("start = %d %q", rec.Code, loc)
	}
	cookie := rec.Result().Cookies()
	if len(cookie) != 1 || cookie[0].Name != signInBindingCookie || !cookie[0].HttpOnly || cookie[0].SameSite != http.SameSiteLaxMode ||
		cookie[0].Path != "/api/v1/auth" || cookie[0].MaxAge != 600 || strings.Contains(loc, cookie[0].Value) {
		t.Fatalf("binding cookie = %+v", cookie)
	}
	rec = serve(h, httptestRequest(http.MethodGet, "/api/v1/auth/complete?ticket=x", ""))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" || refusalCookie(rec) == nil {
		t.Fatalf("completion without a binding = %d %q, cookies %q", rec.Code, rec.Header().Get("Location"), rec.Header().Values("Set-Cookie"))
	}
	rec = serve(h, httptestRequest(http.MethodGet, "/api/v1/auth/sign-in-options", ""))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) !=
		`{"local_password":"all","password_form":"shown","entries":[{"source":"acme","label":"Acme","url":"/api/v1/auth/sign-in/start?source=acme"}]}` {
		t.Fatalf("options = %d %s", rec.Code, rec.Body)
	}
	for _, path := range []string{"/api/v1/auth/sign-in-options", "/api/v1/auth/sign-in/start?source=acme", "/api/v1/auth/complete?ticket=x"} {
		if rec := serve(h, httptestRequest(http.MethodPost, path, "")); rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s = %d, want 405", path, rec.Code)
		}
	}
	// Without extensions there are no entries, the password form is all, and
	// only the completion's own refusals are listed.
	rec = serve(Router(Deps{}), httptestRequest(http.MethodGet, "/api/v1/auth/sign-in-options", ""))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"local_password":"all","password_form":"shown","entries":[]}` {
		t.Fatalf("community options = %d %s", rec.Code, rec.Body)
	}
	rec = serve(Router(Deps{}, auth.SessionPolicy{LocalPassword: auth.LocalPasswordLocalAdmin}),
		httptestRequest(http.MethodGet, "/api/v1/auth/sign-in-options", ""))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"local_password":"local_admin","password_form":"shown","entries":[]}` {
		t.Fatalf("options with local_password local_admin and no source = %d %s", rec.Code, rec.Body)
	}
	// Only local administrators use a password and a source is offered: the
	// server folds the form behind their link.
	folded := Router(Deps{Extensions: ExtensionDeps{Features: gate, Accounts: fakeRedeemer{},
		Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Community: true}}}},
		SignIns: []SignInOption{{Source: "acme", Label: "Acme", Start: "/x/fake/start", Module: "fake"}}}},
		auth.SessionPolicy{LocalPassword: auth.LocalPasswordLocalAdmin})
	rec = serve(folded, httptestRequest(http.MethodGet, "/api/v1/auth/sign-in-options", ""))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) !=
		`{"local_password":"local_admin","password_form":"folded","entries":[{"source":"acme","label":"Acme","url":"/api/v1/auth/sign-in/start?source=acme"}]}` {
		t.Fatalf("options with local_admin and a source = %d %s", rec.Code, rec.Body)
	}
	var round dto.SignInOptions
	if err := json.Unmarshal(rec.Body.Bytes(), &round); err != nil || round.PasswordForm != "folded" || round.Refusal != nil || len(round.Entries) != 1 {
		t.Fatalf("round trip = %+v %v", round, err)
	}
	// local_password all with a source keeps the form shown.
	shown := Router(Deps{Extensions: ExtensionDeps{Features: gate, Accounts: fakeRedeemer{},
		Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Community: true}}}},
		SignIns: []SignInOption{{Source: "acme", Label: "Acme", Start: "/x/fake/start", Module: "fake"}}}},
		auth.SessionPolicy{LocalPassword: auth.LocalPasswordAll})
	if rec := serve(shown, httptestRequest(http.MethodGet, "/api/v1/auth/sign-in-options", "")); !strings.Contains(rec.Body.String(), `"password_form":"shown"`) {
		t.Fatalf("options with all and a source = %s", rec.Body)
	}
}

// refusalCookie is the refusal cookie a response sets, or nil.
func refusalCookie(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == signInRefusalCookie && c.MaxAge > 0 {
			return c
		}
	}
	return nil
}

// A completion redeems the ticket for the source the browser started with,
// under the handle made for that source and binding, and each refusal lands
// on the sign-in page with the code that names it: a disabled account, a
// source withdrawn since the ticket was issued, and a server fault, which is
// not a ticket problem.
func TestSignInCompletionAsksForTheStartedSourceAndNamesEachRefusal(t *testing.T) {
	src := &switchSource{}
	src.set(map[featuregate.Key]featuregate.Availability{"fake.things": {Access: featuregate.Full}})
	gate := mustGate(t, src, featuregate.Feature{Key: "fake.things"})
	router := func(red fakeRedeemer) http.Handler {
		return Router(Deps{Extensions: ExtensionDeps{Features: gate, Accounts: red,
			Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
				{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Feature: "fake.things"}}}},
			SignIns: []SignInOption{{Source: "acme", Label: "Acme", Start: "/x/fake/start", Module: "fake"}}}})
	}
	// complete answers where the completion sent the browser and, on the
	// sign-in page, the refusal it shows: "/login CODE".
	complete := func(h http.Handler, cookie string) string {
		req := httptestRequest(http.MethodGet, "/api/v1/auth/complete?ticket=t", "")
		req.AddCookie(&http.Cookie{Name: signInBindingCookie, Value: cookie})
		rec := serve(h, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("completion = %d %s", rec.Code, rec.Body)
		}
		loc := rec.Header().Get("Location")
		if c := refusalCookie(rec); c != nil {
			opts := httptestRequest(http.MethodGet, "/api/v1/auth/sign-in-options", "")
			opts.AddCookie(c)
			var o dto.SignInOptions
			if err := json.Unmarshal(serve(h, opts).Body.Bytes(), &o); err != nil || o.Refusal == nil {
				t.Fatalf("the refusal cookie of %q reads as %+v %v", loc, o, err)
			}
			loc += " " + o.Refusal.Code
		}
		return loc
	}

	var source, handle string
	h := router(fakeRedeemer{source: &source, handle: &handle})
	rec := serve(h, httptestRequest(http.MethodGet, "/api/v1/auth/sign-in/start?source=acme", ""))
	started := rec.Result().Cookies()[0].Value
	sent := strings.TrimPrefix(rec.Header().Get("Location"), "/api/v1/x/fake/start?handle=")
	if !strings.HasPrefix(started, "acme.") {
		t.Fatalf("binding cookie = %q, want it to name the source", started)
	}
	if got := complete(h, started); got != "/login IDENTITY_TICKET_INVALID" || source != "acme" || handle != sent {
		t.Fatalf("completion asked for %q %q (handle sent %q), landed on %q", source, handle, sent, got)
	}
	// The same binding under another source's name: a source nobody offers
	// is refused before any redemption, and its handle differs anyway.
	_, binding, _ := strings.Cut(started, ".")
	source = ""
	if got := complete(h, "beta."+binding); got != "/login IDENTITY_SOURCE_UNAVAILABLE" || source != "" {
		t.Fatalf("a binding renamed to beta = %q, redeemer asked for %q", got, source)
	}
	ah := &apiHandlers{d: Deps{Extensions: ExtensionDeps{Accounts: fakeRedeemer{}}}}
	if ah.signInHandle("acme", binding) != sent || ah.signInHandle("beta", binding) == sent {
		t.Fatal("the handle is not the source's and the binding's")
	}
	if got := complete(h, binding); got != "/login IDENTITY_TICKET_INVALID" {
		t.Fatalf("a binding without a source = %q", got)
	}

	if got := complete(router(fakeRedeemer{err: store.ErrUserDisabled}), started); got != "/login USER_DISABLED" {
		t.Fatalf("a disabled account = %q", got)
	}
	if got := complete(router(fakeRedeemer{err: errors.New("database is locked")}), started); got != "/login SERVICE_UNAVAILABLE" {
		t.Fatalf("a store failure = %q", got)
	}
	src.set(map[featuregate.Key]featuregate.Availability{"fake.things": {Access: featuregate.Locked}})
	source = ""
	if got := complete(router(fakeRedeemer{user: &store.User{ID: 7, Username: "alice", Role: "user"}, source: &source, handle: &handle}), started); got != "/login IDENTITY_SOURCE_UNAVAILABLE" || source != "" {
		t.Fatalf("a source locked since the ticket was issued = %q, redeemer asked for %q", got, source)
	}
}

// While the platform is limited, a module's sign-in routes (its entry's start
// and the callbacks it declared) are served, since they are how a browser
// signs in; the module's other public routes and its signed-in routes follow
// the limit like any route.
func TestALimitedPlatformServesOnlyTheDeclaredSignInRoutes(t *testing.T) {
	limiter := newSwitchLimiter(featuregate.Full)
	gate := mustGate(t, nil)
	h := Router(Deps{Extensions: ExtensionDeps{Features: gate, Accounts: fakeRedeemer{}, Platform: limiter,
		Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Community: true},
			{Method: http.MethodPost, Pattern: "/x/fake/callback", Access: AccessPublic, Community: true},
			{Method: http.MethodPost, Pattern: "/x/fake/hook", Access: AccessPublic, Community: true},
			{Method: http.MethodPost, Pattern: "/x/fake/settings", Access: AccessAdmin, Community: true},
		}}},
		SignIns: []SignInOption{{Source: "acme", Label: "Acme", Start: "/x/fake/start", Module: "fake",
			Callbacks: []SignInRoute{{Method: http.MethodPost, Pattern: "/x/fake/callback"}}}}}})
	for _, tc := range []struct {
		name, method, path string
		full, locked       int
	}{
		{"the core's sign-in start", http.MethodGet, "/api/v1/auth/sign-in/start?source=acme", http.StatusFound, http.StatusFound},
		{"the entry's start", http.MethodGet, "/api/v1/x/fake/start", http.StatusOK, http.StatusOK},
		{"the declared callback", http.MethodPost, "/api/v1/x/fake/callback", http.StatusOK, http.StatusOK},
		{"a public route no entry declares", http.MethodPost, "/api/v1/x/fake/hook", http.StatusOK, http.StatusUnauthorized},
		{"a signed-in route", http.MethodPost, "/api/v1/x/fake/settings", http.StatusUnauthorized, http.StatusUnauthorized},
	} {
		for _, state := range []struct {
			access featuregate.Access
			want   int
		}{{featuregate.Full, tc.full}, {featuregate.Locked, tc.locked}, {featuregate.ReadOnly, tc.locked}} {
			limiter.set(PlatformLimit{Access: state.access})
			req := httptestRequest(tc.method, tc.path, "")
			req.RemoteAddr = "198.51.100.20:1"
			if rec := serve(h, req); rec.Code != state.want {
				t.Errorf("%s under %s = %d %s, want %d", tc.name, state.access, rec.Code, rec.Body, state.want)
			}
		}
	}
	// A callback that is not one of the module's public routes is refused
	// when the router is built.
	got := routerPanic(Deps{Extensions: ExtensionDeps{Features: gate, Accounts: fakeRedeemer{},
		Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Community: true},
			{Method: http.MethodPost, Pattern: "/x/fake/settings", Access: AccessAdmin, Community: true},
		}}},
		SignIns: []SignInOption{{Source: "acme", Start: "/x/fake/start", Module: "fake",
			Callbacks: []SignInRoute{{Method: http.MethodPost, Pattern: "/x/fake/settings"}}}}}})
	if !strings.Contains(got, "is not one of its AccessPublic routes") {
		t.Fatalf("a signed-in route named as a callback = %q", got)
	}
}

// A public route never reads or renews a session: a browser that sends a
// valid session cookie reaches the handler with no claims, and the answer
// sets no cookie, while the same cookie on a signed-in route is read and
// renewed.
func TestAPublicRouteNeitherReadsNorRenewsTheSession(t *testing.T) {
	gate := mustGate(t, nil)
	rig := newTokenRig(t, func(d *Deps) {
		d.Extensions = ExtensionDeps{Features: gate, Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodPost, Pattern: "/x/fake/callback", Access: AccessPublic, Community: true},
			{Method: http.MethodPost, Pattern: "/x/fake/mine", Access: AccessRead, Community: true},
		}}}}
	})
	admin, _ := rig.st.VerifyUser("admin", "gpuworks-test-password-2026")
	raw, _, err := rig.st.CreateManagementSession(admin, time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	call := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.AddCookie(&http.Cookie{Name: managementCookie, Value: raw})
		return serve(rig.h, req)
	}
	rec := call("/api/v1/x/fake/callback")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"claims":false`) || len(rec.Header().Values("Set-Cookie")) != 0 {
		t.Fatalf("public route with a session cookie = %d %s, cookies %q", rec.Code, rec.Body, rec.Header().Values("Set-Cookie"))
	}
	rec = call("/api/v1/x/fake/mine")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"claims":true`) || len(rec.Header().Values("Set-Cookie")) != 1 {
		t.Fatalf("signed-in route with the same cookie = %d %s, cookies %q", rec.Code, rec.Body, rec.Header().Values("Set-Cookie"))
	}
}

// Each sign-in route is limited per client address like the public routes:
// a burst of 30, then 429 with Retry-After; another address has its own
// bucket, and so has each route.
func TestSignInRoutesAreLimitedPerAddress(t *testing.T) {
	h := Router(Deps{})
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/api/v1/auth/sign-in-options", http.StatusOK},
		{"/api/v1/auth/sign-in/start?source=acme", http.StatusNotFound},
		{"/api/v1/auth/complete?ticket=x", http.StatusFound},
	} {
		call := func(ip string) *httptest.ResponseRecorder {
			req := httptestRequest(http.MethodGet, tc.path, "")
			req.RemoteAddr = ip + ":1234"
			return serve(h, req)
		}
		for i := 0; i < 30; i++ {
			if rec := call("198.51.100.30"); rec.Code != tc.want {
				t.Fatalf("%s %d within the burst = %d", tc.path, i+1, rec.Code)
			}
		}
		rec := call("198.51.100.30")
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" || codeOfBody(rec) != "TOO_MANY_REQUESTS" {
			t.Fatalf("%s past the burst = %d %q %s", tc.path, rec.Code, rec.Header().Get("Retry-After"), rec.Body)
		}
		if rec := call("203.0.113.30"); rec.Code != tc.want {
			t.Fatalf("%s from another address = %d", tc.path, rec.Code)
		}
	}
}
