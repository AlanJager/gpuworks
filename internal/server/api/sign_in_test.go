package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/usagereport"
)

// fakeRedeemer answers every redemption with user and err (no user and
// ErrSignInTicketInvalid by default) and records the source and handle it was
// asked with.
type fakeRedeemer struct {
	user   *store.User
	err    error
	source *string
	handle *string
	// discarded records the tickets DiscardSignInTicket was asked to spend.
	discarded *[]string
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
func (f fakeRedeemer) DiscardSignInTicket(ticket string) error {
	if f.discarded != nil {
		*f.discarded = append(*f.discarded, ticket)
	}
	return nil
}
func (fakeRedeemer) BindingKey() []byte { return []byte("k") }
func (fakeRedeemer) RefusalKey() []byte { return []byte("r") }

// A sign-in entry must start at one of its module's public GET routes marked
// SignIn, and entries need a redeemer.
func TestSignInEntriesMustStartAtAPublicSignInGet(t *testing.T) {
	gate := mustGate(t, nil, featuregate.Feature{Key: "fake.things"})
	routes := []RouteSpec{
		{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Community: true, SignIn: true},
		{Method: http.MethodGet, Pattern: "/x/fake/plain", Access: AccessPublic, Community: true},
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
		{"not SignIn", SignInOption{Source: "acme", Start: "/x/fake/plain", Module: "fake"}, fakeRedeemer{}, "which is not marked SignIn"},
		{"another module's", SignInOption{Source: "acme", Start: "/x/fake/start", Module: "other"}, fakeRedeemer{}, "not one of its AccessPublic GET routes"},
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
// a start for a source nobody offers lands on the sign-in page, never
// anywhere else.
func TestSignInRefusalsAreCodesAndNeverRedirectElsewhere(t *testing.T) {
	gate := mustGate(t, nil, featuregate.Feature{Key: "fake.things"})
	h := Router(Deps{Extensions: ExtensionDeps{Features: gate, Accounts: fakeRedeemer{},
		Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Community: true, SignIn: true}}}},
		SignIns: []SignInOption{{Source: "acme", Label: "Acme", Start: "/x/fake/start", Module: "fake"}}}})

	// A source nobody offers sends the browser to the sign-in page, never
	// anywhere it names, with IDENTITY_SOURCE_UNAVAILABLE and no params: a
	// made-up name is not echoed back.
	rec := serve(h, httptestRequest(http.MethodGet, "/api/v1/auth/sign-in/start?source=//evil.example.com", ""))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" {
		t.Fatalf("unknown source = %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	if got := optionsWith(h, refusalCookie(rec)); !strings.HasSuffix(got, `"refusal":{"code":"IDENTITY_SOURCE_UNAVAILABLE","message":"signing in through this identity source is not available now"}}`) {
		t.Fatalf("unknown source's refusal = %s", got)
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
	// Without extensions there are no entries, the password form is shown,
	// and there is no refusal.
	rec = serve(Router(Deps{}), httptestRequest(http.MethodGet, "/api/v1/auth/sign-in-options", ""))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"local_password":"all","password_form":"shown","entries":[]}` {
		t.Fatalf("community options = %d %s", rec.Code, rec.Body)
	}
	rec = serve(Router(Deps{}, auth.SessionPolicy{LocalPassword: auth.LocalPasswordLocalAdmin}),
		httptestRequest(http.MethodGet, "/api/v1/auth/sign-in-options", ""))
	// Only local administrators use a password and no source is offered at
	// all: the form stays shown, and the page is told that waiting will not
	// help.
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"local_password":"local_admin","password_form":"shown","entries":[],`+
		`"notice":{"code":"IDENTITY_SOURCES_NOT_CONFIGURED","message":"only local administrators can sign in with a password, and this server offers no identity source"}}` {
		t.Fatalf("options with local_password local_admin and no source = %d %s", rec.Code, rec.Body)
	}
	// A source is offered but its feature is locked for now: the page is
	// told that no source can sign anyone in now.
	lockedSrc := &switchSource{}
	lockedSrc.set(map[featuregate.Key]featuregate.Availability{"fake.things": {Access: featuregate.Locked}})
	withdrawn := Router(Deps{Extensions: ExtensionDeps{Features: mustGate(t, lockedSrc, featuregate.Feature{Key: "fake.things"}), Accounts: fakeRedeemer{},
		Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Feature: "fake.things", SignIn: true}}}},
		SignIns: []SignInOption{{Source: "acme", Label: "Acme", Start: "/x/fake/start", Module: "fake"}}}},
		auth.SessionPolicy{LocalPassword: auth.LocalPasswordLocalAdmin})
	rec = serve(withdrawn, httptestRequest(http.MethodGet, "/api/v1/auth/sign-in-options", ""))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"local_password":"local_admin","password_form":"shown","entries":[],`+
		`"notice":{"code":"IDENTITY_SOURCES_UNAVAILABLE","message":"only local administrators can sign in with a password, and no identity source can sign anyone in now"}}` {
		t.Fatalf("options with local_password local_admin and a withdrawn source = %d %s", rec.Code, rec.Body)
	}
	// Only local administrators use a password and a source is offered: the
	// server folds the form behind their link.
	folded := Router(Deps{Extensions: ExtensionDeps{Features: gate, Accounts: fakeRedeemer{},
		Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Community: true, SignIn: true}}}},
		SignIns: []SignInOption{{Source: "acme", Label: "Acme", Start: "/x/fake/start", Module: "fake"}}}},
		auth.SessionPolicy{LocalPassword: auth.LocalPasswordLocalAdmin})
	rec = serve(folded, httptestRequest(http.MethodGet, "/api/v1/auth/sign-in-options", ""))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) !=
		`{"local_password":"local_admin","password_form":"folded","entries":[{"source":"acme","label":"Acme","url":"/api/v1/auth/sign-in/start?source=acme"}]}` {
		t.Fatalf("options with local_admin and a source = %d %s", rec.Code, rec.Body)
	}
	var round dto.SignInOptions
	if err := json.Unmarshal(rec.Body.Bytes(), &round); err != nil || round.PasswordForm != "folded" || round.Refusal != nil || round.Notice != nil || len(round.Entries) != 1 {
		t.Fatalf("round trip = %+v %v", round, err)
	}
	// local_password all with a source keeps the form shown.
	shown := Router(Deps{Extensions: ExtensionDeps{Features: gate, Accounts: fakeRedeemer{},
		Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Community: true, SignIn: true}}}},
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
				{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Feature: "fake.things", SignIn: true}}}},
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
	// It names the source.
	req := httptestRequest(http.MethodGet, "/api/v1/auth/complete?ticket=t", "")
	req.AddCookie(&http.Cookie{Name: signInBindingCookie, Value: started})
	h = router(fakeRedeemer{})
	if got := optionsWith(h, refusalCookie(serve(h, req))); !strings.Contains(got, `"refusal":{"code":"IDENTITY_SOURCE_UNAVAILABLE","params":{"source":"acme"}`) {
		t.Fatalf("a withdrawn source's refusal = %s", got)
	}
	// A binding cookie naming a source nobody offers does not get the name
	// echoed back on the sign-in page.
	req = httptestRequest(http.MethodGet, "/api/v1/auth/complete?ticket=t", "")
	req.AddCookie(&http.Cookie{Name: signInBindingCookie, Value: "made_up." + binding})
	if got := optionsWith(h, refusalCookie(serve(h, req))); !strings.Contains(got, `"refusal":{"code":"IDENTITY_SOURCE_UNAVAILABLE","message":`) {
		t.Fatalf("an unknown source's refusal = %s", got)
	}
}

// A ticket presented where it cannot be redeemed is spent: without a binding
// cookie, with a malformed one, or for a withdrawn source, the completion
// asks the redeemer to discard it.
func TestATicketThatCannotBeRedeemedHereIsSpent(t *testing.T) {
	src := &switchSource{}
	src.set(map[featuregate.Key]featuregate.Availability{"fake.things": {Access: featuregate.Full}})
	gate := mustGate(t, src, featuregate.Feature{Key: "fake.things"})
	var discarded []string
	h := Router(Deps{Extensions: ExtensionDeps{Features: gate, Accounts: fakeRedeemer{discarded: &discarded},
		Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Feature: "fake.things", SignIn: true}}}},
		SignIns: []SignInOption{{Source: "acme", Label: "Acme", Start: "/x/fake/start", Module: "fake"}}}})
	complete := func(ticket string, cookie *http.Cookie) {
		req := httptestRequest(http.MethodGet, "/api/v1/auth/complete?ticket="+ticket, "")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if rec := serve(h, req); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" {
			t.Fatalf("completion of %s = %d %q", ticket, rec.Code, rec.Header().Get("Location"))
		}
	}
	complete("no-cookie", nil)
	complete("bad-cookie", &http.Cookie{Name: signInBindingCookie, Value: "nodot"})
	src.set(map[featuregate.Key]featuregate.Availability{"fake.things": {Access: featuregate.Locked}})
	complete("withdrawn", &http.Cookie{Name: signInBindingCookie, Value: "acme.b"})
	if strings.Join(discarded, ",") != "no-cookie,bad-cookie,withdrawn" {
		t.Fatalf("discarded = %v, want every ticket presented", discarded)
	}
}

// Each sign-in route is limited per client address like the public routes:
// a burst of 30, then 429 with Retry-After; another address has its own
// bucket, and so has each route. The clock stands still, so the burst
// refills nothing however long the requests take.
func TestSignInRoutesAreLimitedPerAddress(t *testing.T) {
	h := routerAt(Deps{}, fixedClock)
	for _, tc := range []struct {
		path  string
		want  int
		burst int
	}{
		// The options only read memory: a whole office behind one address
		// fits in their budget.
		{"/api/v1/auth/sign-in-options", http.StatusOK, signInOptionsBurst},
		{"/api/v1/auth/sign-in/start?source=acme", http.StatusFound, 30},
		{"/api/v1/auth/complete?ticket=x", http.StatusFound, 30},
	} {
		call := func(ip string) *httptest.ResponseRecorder {
			req := httptestRequest(http.MethodGet, tc.path, "")
			req.RemoteAddr = ip + ":1234"
			return serve(h, req)
		}
		for i := 0; i < tc.burst; i++ {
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

// A router without any AccessPublic route still limits its sign-in routes,
// with one limiter made when the router is built: concurrent first requests
// share it (run with -race; a limiter made lazily in the handler races).
// The clock stands still, so exactly the burst is served.
func TestSignInRoutesShareOneLimiterFromTheStart(t *testing.T) {
	h := routerAt(Deps{}, fixedClock)
	var wg sync.WaitGroup
	codes := make([]int, signInOptionsBurst+100)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptestRequest(http.MethodGet, "/api/v1/auth/sign-in-options", "")
			req.RemoteAddr = "198.51.100.77:1234"
			codes[i] = serve(h, req).Code
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		if c == http.StatusOK {
			ok++
		}
	}
	if ok != signInOptionsBurst {
		t.Fatalf("%d of %d concurrent requests from one address were served, want the burst of %d: the requests did not share one limiter", ok, len(codes), signInOptionsBurst)
	}
}

// fixedClock is a clock that never moves.
func fixedClock() time.Time { return time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC) }

// A start for a source this server offers counts as a failed sign-in when
// the source is withdrawn; a start for a source nobody offers does not
// count, so made-up sources cannot inflate the failed sign-ins.
func TestOnlyAKnownSourcesFailedStartCounts(t *testing.T) {
	src := &switchSource{}
	src.set(map[featuregate.Key]featuregate.Availability{"fake.things": {Access: featuregate.Locked}})
	usage := &fakeUsageReport{}
	h := routerAt(Deps{UsageReport: usage, Extensions: ExtensionDeps{Features: mustGate(t, src, featuregate.Feature{Key: "fake.things"}), Accounts: fakeRedeemer{},
		Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Feature: "fake.things", SignIn: true}}}},
		SignIns: []SignInOption{{Source: "acme", Label: "Acme", Start: "/x/fake/start", Module: "fake"}}}}, fixedClock)
	failed := func() int {
		n := 0
		for _, c := range usage.counters.Drain()[usagereport.KindLogin] {
			if c.Name == "failed" {
				n += c.N
			}
		}
		return n
	}
	for _, source := range []string{"made_up", "https://example.com", ""} {
		if rec := serve(h, httptestRequest(http.MethodGet, "/api/v1/auth/sign-in/start?source="+url.QueryEscape(source), "")); rec.Code != http.StatusFound {
			t.Fatalf("start of %q = %d", source, rec.Code)
		}
	}
	if n := failed(); n != 0 {
		t.Fatalf("starts of unknown sources counted %d failed sign-ins", n)
	}
	if rec := serve(h, httptestRequest(http.MethodGet, "/api/v1/auth/sign-in/start?source=acme", "")); rec.Code != http.StatusFound {
		t.Fatalf("start of a withdrawn source = %d", rec.Code)
	}
	if n := failed(); n != 1 {
		t.Fatalf("a withdrawn source's start counted %d failed sign-ins, want 1", n)
	}
}
