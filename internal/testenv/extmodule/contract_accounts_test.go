package extmodule

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/accounts"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// fakeIdentity is an identity connector without an external identity
// provider: its start route signs in the subject named in the query at once
// and sends the browser to the core's completion, the way a real connector
// does after its callback. hold keeps the ticket URL instead of redirecting,
// so a test can carry it to another browser.
type fakeIdentity struct {
	name           string
	sources        []string
	provide        atomic.Uint32
	host           *app.Host
	accounts       *accounts.Accounts
	sharesFeatures bool
	// declareErr is what DeclareIdentitySources answered.
	declareErr error
	lastURL    atomic.Pointer[string]
	// lastHandle is the handle the core sent its start route.
	lastHandle atomic.Pointer[string]
}

func (m *fakeIdentity) Name() string { return m.name }

func (m *fakeIdentity) Init(_ context.Context, h *app.Host) error {
	m.host, m.accounts = h, h.Accounts()
	if m.declareErr = h.DeclareIdentitySources(m.sources...); m.declareErr != nil {
		// Kept, not returned: the exclusivity test needs a server that starts
		// so it can read the refusal. The module then starts with no routes
		// and no sign-in entry.
		return nil //nolint:nilerr // the refusal is what the test reads
	}
	h.DeclareFeatures(featuregate.Feature{Key: m.feature()})
	// A server has one feature source; a second connector's feature is
	// answered by the first's.
	if !m.sharesFeatures {
		if err := h.ProvideFeatures(fakeAccess{m}); err != nil {
			return err
		}
	}
	h.MountAPI(fakeIdentityRoutes{m})
	return h.OfferSignIn(app.SignInEntry{Source: m.sources[0], Label: "Acme ID", Start: "/x/" + m.name + "/start"})
}

// feature gates the module's start route and so its sign-in entry.
func (m *fakeIdentity) feature() featuregate.Key { return featuregate.Key(m.name + ".sign_in") }

func newFakeIdentity(name string, sources ...string) *fakeIdentity {
	if len(sources) == 0 {
		sources = []string{"acme"}
	}
	m := &fakeIdentity{name: name, sources: sources}
	m.provide.Store(uint32(featuregate.Full))
	return m
}

type fakeAccess struct{ m *fakeIdentity }

func (a fakeAccess) Availability(featuregate.Key) featuregate.Availability {
	return featuregate.Availability{Access: featuregate.Access(a.m.provide.Load())}
}

type fakeIdentityRoutes struct{ m *fakeIdentity }

func (r fakeIdentityRoutes) Name() string { return r.m.name }

func (r fakeIdentityRoutes) Routes(mt api.Mounter) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	// The identity source posts its answer back (a SAML response): part of
	// signing in, so marked SignIn like the start.
	mt.Handle(api.RouteSpec{Method: http.MethodPost, Pattern: "/x/" + r.m.name + "/callback", Access: api.AccessPublic,
		Action: r.m.name + ".callback", Feature: r.m.feature(), SignIn: true}, ok)
	// A public write that is not part of signing in.
	mt.Handle(api.RouteSpec{Method: http.MethodPost, Pattern: "/x/" + r.m.name + "/hook", Access: api.AccessPublic,
		Action: r.m.name + ".hook", Feature: r.m.feature()}, ok)
	mt.Handle(api.RouteSpec{Method: http.MethodGet, Pattern: "/x/" + r.m.name + "/start", Access: api.AccessPublic,
		Action: r.m.name + ".start", Feature: r.m.feature(), SignIn: true}, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		handle := q.Get("handle")
		r.m.lastHandle.Store(&handle)
		if q.Get("refuse") != "" {
			// The identity source said no: the connector refuses through
			// the core, for its own source or, to test the core, for the
			// one the query names.
			source := r.m.sources[0]
			if other := q.Get("refuse_as"); other != "" {
				source = other
			}
			r.m.host.RefuseSignIn(w, req, source, errors.New("the identity source refused"))
			return
		}
		profile := accounts.Profile{Username: q.Get("username")}
		if q.Get("hold") == "" {
			r.m.host.CompleteSignIn(w, req, r.m.sources[0], q.Get("subject"), profile, handle)
			return
		}
		// Held: keep the ticket URL for the test to carry elsewhere.
		ticket, err := r.m.accounts.SignIn(r.m.sources[0], q.Get("subject"), profile, handle)
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		target := "/api/v1/auth/complete?ticket=" + url.QueryEscape(ticket)
		r.m.lastURL.Store(&target)
		w.WriteHeader(http.StatusNoContent)
	}))
}

// browser is a client with its own cookies that stops at the console or the
// sign-in page.
func browser(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		if req.URL.Path == "/" || req.URL.Path == "/login" {
			return http.ErrUseLastResponse
		}
		return nil
	}}
}

// refusalOf is the refusal the sign-in page shows c now, read from the sign-in
// options as the page reads it; "" for none.
func refusalOf(t *testing.T, e *testenv.Env, c *http.Client) (code string, params map[string]any) {
	t.Helper()
	resp, err := c.Get(e.URL() + "/api/v1/auth/sign-in-options")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var o struct {
		Refusal *struct {
			Code   string         `json:"code"`
			Params map[string]any `json:"params"`
		} `json:"refusal"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&o); err != nil {
		t.Fatal(err)
	}
	if o.Refusal == nil {
		return "", nil
	}
	return o.Refusal.Code, o.Refusal.Params
}

// get answers the status, the Location and the body of a GET.
func get(t *testing.T, c *http.Client, raw string) (int, string, string) {
	t.Helper()
	resp, err := c.Get(raw)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), string(body)
}

// signedIn reports whether c holds a session the server accepts.
func signedIn(t *testing.T, e *testenv.Env, c *http.Client) bool {
	t.Helper()
	status, _, _ := get(t, c, e.URL()+"/api/v1/auth/me")
	return status == http.StatusOK
}

func identityEnv(t *testing.T, m *fakeIdentity, configure func(*app.Config)) *testenv.Env {
	t.Helper()
	return testenv.NewOnDiskConfigured(t, func(cfg *app.Config) {
		cfg.Extensions = app.Extensions{Modules: []app.Module{m}}
		if configure != nil {
			configure(cfg)
		}
	})
}

// A browser that starts at the core signs in through the connector: the
// core binds the sign-in to it, the connector's ticket is bound to that
// binding, and the completion opens a session. The sign-in options list the
// entry while its feature is available and not while it is locked.
func TestAModuleSignsABrowserInThroughTheCore(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)

	status, _, body := get(t, http.DefaultClient, e.URL()+"/api/v1/auth/sign-in-options")
	want := `{"local_password":"all","password_form":"shown","entries":[{"source":"acme","label":"Acme ID","url":"/api/v1/auth/sign-in/start?source=acme"}]}`
	if status != http.StatusOK || strings.TrimSpace(body) != want {
		t.Fatalf("options = %d %s, want %s", status, body, want)
	}

	c := browser(t)
	start := e.URL() + "/api/v1/auth/sign-in/start?source=acme"
	// The fake connector reads subject and username from its query, so add
	// them to the start URL the core redirects to.
	c.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
			q := req.URL.Query()
			q.Set("subject", "corp:42")
			q.Set("username", "alice")
			req.URL.RawQuery = q.Encode()
		}
		if req.URL.Path == "/" || req.URL.Path == "/login" {
			return http.ErrUseLastResponse
		}
		return nil
	}
	status, location, _ := get(t, c, start)
	if status != http.StatusFound || location != "/" {
		t.Fatalf("sign-in ended at %d %q, want the console", status, location)
	}
	if !signedIn(t, e, c) {
		t.Fatal("the browser has no session after signing in")
	}
	u, _, err := e.Store().LinkedAccount("acme", "corp:42")
	if err != nil || u.Username != "alice" || u.Role != "user" {
		t.Fatalf("account = %+v %v", u, err)
	}

	m.provide.Store(uint32(featuregate.Locked))
	status, _, body = get(t, http.DefaultClient, e.URL()+"/api/v1/auth/sign-in-options")
	if status != http.StatusOK || !strings.Contains(body, `"entries":[]`) {
		t.Fatalf("options with the feature locked = %d %s", status, body)
	}
	status, _, body = get(t, http.DefaultClient, start)
	if status != http.StatusNotFound || !strings.Contains(body, messages.ErrorIdentitySourceUnavailable) {
		t.Fatalf("start with the feature locked = %d %s", status, body)
	}
	status, _, body = get(t, http.DefaultClient, e.URL()+"/api/v1/auth/sign-in/start?source=https://example.com")
	if status != http.StatusNotFound || !strings.Contains(body, messages.ErrorIdentitySourceUnavailable) {
		t.Fatalf("start of an unknown source = %d %s", status, body)
	}
}

// A ticket an attacker obtained in their own browser does not sign a victim
// in: the victim's browser has no binding, or another one (login CSRF).
func TestATicketOnlyCompletesInTheBrowserThatStartedIt(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)

	attacker := browser(t)
	attacker.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
			q := req.URL.Query()
			q.Set("subject", "attacker")
			q.Set("username", "mallory")
			q.Set("hold", "1")
			req.URL.RawQuery = q.Encode()
		}
		return nil
	}
	if status, _, _ := get(t, attacker, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusNoContent {
		t.Fatalf("attacker's sign-in = %d", status)
	}
	ticketURL := *m.lastURL.Load()

	victim := browser(t)
	status, location, _ := get(t, victim, e.URL()+ticketURL)
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("victim without a binding = %d %q", status, location)
	}
	if code, _ := refusalOf(t, e, victim); code != messages.ErrorIdentityTicketInvalid {
		t.Fatalf("victim's sign-in page shows %q", code)
	}
	if signedIn(t, e, victim) {
		t.Fatal("the victim was signed in to the attacker's account")
	}

	// A victim in the middle of their own sign-in has a binding of their
	// own; the attacker's ticket still does not match it. The first try
	// spent it, so issue a fresh one.
	if status, _, _ := get(t, attacker, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusNoContent {
		t.Fatalf("attacker's second sign-in = %d", status)
	}
	ticketURL = *m.lastURL.Load()
	victim.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
			q := req.URL.Query()
			q.Set("subject", "victim")
			q.Set("username", "victor")
			q.Set("hold", "1")
			req.URL.RawQuery = q.Encode()
		}
		return http.ErrUseLastResponse
	}
	// Following only the first redirect sets the victim's binding cookie.
	if status, _, _ := get(t, victim, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusFound {
		t.Fatalf("victim's own start = %d", status)
	}
	status, location, _ = get(t, victim, e.URL()+ticketURL)
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("victim with another binding = %d %q", status, location)
	}
	if code, _ := refusalOf(t, e, victim); code != messages.ErrorIdentityTicketInvalid {
		t.Fatalf("victim's sign-in page shows %q", code)
	}
	if signedIn(t, e, victim) {
		t.Fatal("the victim was signed in to the attacker's account")
	}
}

// A module cannot disable, enable, rename or sign out an administrator, even
// one an administrator linked to its source, and cannot act on a source it
// did not declare; it can on an ordinary user of its source.
func TestAModuleCannotActOnAdministratorsOrOtherSources(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	var admin store.User
	if err := e.Store().DB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store().LinkIdentity(admin.ID, "acme", "boss"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Store().CreateManagementSession(&admin, time.Hour, time.Hour); err != nil {
		t.Fatal(err)
	}
	acc := m.accounts
	isCode := func(err error, code string) bool {
		var pe *messages.ProductError
		return errors.As(err, &pe) && pe.Code() == code
	}
	if err := acc.Disable("acme", "boss"); !isCode(err, messages.ErrorIdentityProtectedUser) {
		t.Fatalf("disable an administrator = %v", err)
	}
	if err := acc.Enable("acme", "boss"); !isCode(err, messages.ErrorIdentityProtectedUser) {
		t.Fatalf("enable an administrator = %v", err)
	}
	if _, err := acc.RevokeSessions("acme", "boss"); !isCode(err, messages.ErrorIdentityProtectedUser) {
		t.Fatalf("sign out an administrator = %v", err)
	}
	if _, err := acc.Upsert("acme", "boss", accounts.Profile{Username: "renamed"}); !isCode(err, messages.ErrorIdentityProtectedUser) {
		t.Fatalf("rename an administrator = %v", err)
	}
	if got, err := e.Store().UserByID(admin.ID); err != nil || got.Username != "admin" || got.DisabledAt != nil {
		t.Fatalf("administrator after the refusals = %+v %v", got, err)
	}
	var sessions int64
	if err := e.Store().DB().Model(&store.ManagementSession{}).Where("user_id = ?", admin.ID).Count(&sessions).Error; err != nil || sessions == 0 {
		t.Fatalf("administrator's sessions = %d %v", sessions, err)
	}
	if _, err := acc.Upsert("acme", "boss", accounts.Profile{Username: "admin"}); err != nil {
		t.Fatalf("an upsert that changes nothing on an administrator = %v", err)
	}

	if _, err := acc.Upsert("other", "x", accounts.Profile{Username: "x"}); !isCode(err, messages.ErrorIdentitySourceConflict) {
		t.Fatalf("upsert in a source the module does not own = %v", err)
	}
	if err := acc.Disable("other", "x"); !isCode(err, messages.ErrorIdentitySourceConflict) {
		t.Fatalf("disable in a source the module does not own = %v", err)
	}
	if _, _, err := acc.List("other", 0, 10); !isCode(err, messages.ErrorIdentitySourceConflict) {
		t.Fatalf("list a source the module does not own = %v", err)
	}

	if _, err := acc.Upsert("acme", "corp:1", accounts.Profile{Username: "erin"}); err != nil {
		t.Fatal(err)
	}
	if err := acc.Disable("acme", "corp:1"); err != nil {
		t.Fatalf("disable an ordinary user = %v", err)
	}
	if _, err := acc.Upsert("acme", "corp:1", accounts.Profile{Username: "erin.e"}); err != nil {
		t.Fatalf("rename an ordinary user = %v", err)
	}
	page, next, err := acc.List("acme", 0, 10)
	if err != nil || next != 0 || len(page) != 2 || !page[0].Protected || page[1].Protected || !page[1].Disabled || page[1].Username != "erin.e" {
		t.Fatalf("list = %+v next=%d err=%v", page, next, err)
	}
	if err := acc.Enable("acme", "corp:1"); err != nil {
		t.Fatal(err)
	}
}

// A source belongs to one module; a module that declares another's source is
// refused, and the sign-in of an unlinked identity is refused when the site
// creates no accounts.
func TestIdentitySourcesAreExclusiveAndProvisioningIsTheSites(t *testing.T) {
	first := newFakeIdentity("fakeid")
	second := newFakeIdentity("otherid")
	testenv.NewOnDiskConfigured(t, func(cfg *app.Config) {
		cfg.Extensions = app.Extensions{Modules: []app.Module{first, second}}
	})
	var pe *messages.ProductError
	if !errors.As(second.declareErr, &pe) || pe.Code() != messages.ErrorIdentitySourceConflict {
		t.Fatalf("a second module declaring acme = %v", second.declareErr)
	}
	if err := first.host.DeclareIdentitySources("late"); !errors.Is(err, app.ErrHostClosed) {
		t.Fatalf("declaring after Init = %v, want ErrHostClosed", err)
	}

	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, func(cfg *app.Config) { cfg.AuthExternalProvision = serverconfig.ProvisionExisting })
	c := browser(t)
	c.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
			q := req.URL.Query()
			q.Set("subject", "stranger")
			q.Set("username", "stranger")
			req.URL.RawQuery = q.Encode()
		}
		if req.URL.Path == "/login" {
			return http.ErrUseLastResponse
		}
		return nil
	}
	status, location, _ := get(t, c, e.URL()+"/api/v1/auth/sign-in/start?source=acme")
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("an unlinked sign-in under provision: existing = %d %q", status, location)
	}
	if code, _ := refusalOf(t, e, c); code != messages.ErrorIdentityNotProvisioned {
		t.Fatalf("the sign-in page shows %q under provision: existing", code)
	}
	if _, _, err := e.Store().LinkedAccount("acme", "stranger"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an account was created: %v", err)
	}
}

// heldSignIn starts a sign-in through source in c with the connector holding
// the ticket, so c has the binding and the test decides when to complete.
func heldSignIn(t *testing.T, e *testenv.Env, c *http.Client, module, source, subject, username string) {
	t.Helper()
	c.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/x/"+module+"/start") {
			q := req.URL.Query()
			q.Set("subject", subject)
			q.Set("username", username)
			q.Set("hold", "1")
			req.URL.RawQuery = q.Encode()
		}
		if req.URL.Path == "/" || req.URL.Path == "/login" {
			return http.ErrUseLastResponse
		}
		return nil
	}
	if status, _, body := get(t, c, e.URL()+"/api/v1/auth/sign-in/start?source="+source); status != http.StatusNoContent {
		t.Fatalf("held sign-in through %s = %d %s", source, status, body)
	}
}

// A ticket another connector obtained with the handle a browser was given for
// one source does not complete that browser's sign-in: the handle is the
// source's, and so is the ticket the browser may redeem.
func TestATicketOfAnotherSourceDoesNotCompleteASignIn(t *testing.T) {
	first := newFakeIdentity("fakeid", "acme")
	second := newFakeIdentity("otherid", "beta")
	second.sharesFeatures = true
	e := testenv.NewOnDiskConfigured(t, func(cfg *app.Config) {
		cfg.Extensions = app.Extensions{Modules: []app.Module{first, second}}
	})
	victim := browser(t)
	heldSignIn(t, e, victim, "fakeid", "acme", "victim", "victor")
	handle := *first.lastHandle.Load()
	ticket, err := second.accounts.SignIn("beta", "attacker", accounts.Profile{Username: "mallory"}, handle)
	if err != nil {
		t.Fatal(err)
	}
	status, location, _ := get(t, victim, e.URL()+"/api/v1/auth/complete?ticket="+url.QueryEscape(ticket))
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("another source's ticket = %d %q", status, location)
	}
	if code, _ := refusalOf(t, e, victim); code != messages.ErrorIdentityTicketInvalid {
		t.Fatalf("the sign-in page shows %q", code)
	}
	if signedIn(t, e, victim) {
		t.Fatal("the browser was signed in through a source it did not start with")
	}
}

// A ticket issued before the source's feature was locked, or before its
// account was disabled, does not open a session: each refusal lands on the
// sign-in page with its own code.
func TestACompletionRefusesAWithdrawnSourceAndADisabledAccount(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)

	c := browser(t)
	heldSignIn(t, e, c, "fakeid", "acme", "corp:5", "frank")
	m.provide.Store(uint32(featuregate.Locked))
	status, location, _ := get(t, c, e.URL()+*m.lastURL.Load())
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("completion after the feature was locked = %d %q", status, location)
	}
	if code, _ := refusalOf(t, e, c); code != messages.ErrorIdentitySourceUnavailable {
		t.Fatalf("the sign-in page shows %q after the feature was locked", code)
	}
	if signedIn(t, e, c) {
		t.Fatal("a withdrawn source opened a session")
	}
	var link store.UserIdentity
	if err := e.Store().DB().Where("source = ? AND subject = ?", "acme", "corp:5").First(&link).Error; err != nil || link.LastSignInAt != nil {
		t.Fatalf("a withdrawn source recorded a sign-in: %+v %v", link, err)
	}

	m.provide.Store(uint32(featuregate.Full))
	c = browser(t)
	heldSignIn(t, e, c, "fakeid", "acme", "corp:5", "frank")
	u, _, err := e.Store().LinkedAccount("acme", "corp:5")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store().DisableUser(u.ID); err != nil {
		t.Fatal(err)
	}
	status, location, _ = get(t, c, e.URL()+*m.lastURL.Load())
	if status != http.StatusFound || location != "/login" {
		t.Fatalf("completion for a disabled account = %d %q", status, location)
	}
	if code, _ := refusalOf(t, e, c); code != messages.ErrorUserDisabled {
		t.Fatalf("the sign-in page shows %q for a disabled account", code)
	}
	if signedIn(t, e, c) {
		t.Fatal("a disabled account opened a session")
	}
}

// A connector that asks for a username another account has gets
// IDENTITY_USERNAME_TAKEN naming it, from a sign-in and from a directory
// sync, and nothing is created.
func TestATakenUsernameIsRefusedWithTheName(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	handle := strings.Repeat("a", 64)
	for name, call := range map[string]func() error{
		"sign-in": func() error {
			_, err := m.accounts.SignIn("acme", "corp:8", accounts.Profile{Username: "admin"}, handle)
			return err
		},
		"upsert": func() error {
			_, err := m.accounts.Upsert("acme", "corp:8", accounts.Profile{Username: "admin"})
			return err
		},
	} {
		var pe *messages.ProductError
		if err := call(); !errors.As(err, &pe) || pe.Code() != messages.ErrorIdentityUsernameTaken || pe.Params()["username"] != "admin" {
			t.Fatalf("%s with a taken username = %v", name, err)
		}
	}
	if _, _, err := e.Store().LinkedAccount("acme", "corp:8"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused account left a link: %v", err)
	}
}

// A connector's callback ends in CompleteSignIn or RefuseSignIn, and the
// sign-in page shows what it refused with: a taken username names it, and a
// refusal at the identity source names the entry's label.
func TestTheSignInPageShowsAConnectorsRefusalWithItsParams(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	via := func(set func(q url.Values)) *http.Client {
		c := browser(t)
		c.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
			if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
				q := req.URL.Query()
				set(q)
				req.URL.RawQuery = q.Encode()
			}
			if req.URL.Path == "/" || req.URL.Path == "/login" {
				return http.ErrUseLastResponse
			}
			return nil
		}
		return c
	}
	c := via(func(q url.Values) { q.Set("subject", "corp:8"); q.Set("username", "admin") })
	if status, location, _ := get(t, c, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusFound || location != "/login" {
		t.Fatalf("a taken username = %d %q", status, location)
	}
	if code, params := refusalOf(t, e, c); code != messages.ErrorIdentityUsernameTaken || params["username"] != "admin" {
		t.Fatalf("the sign-in page shows %q %v for a taken username", code, params)
	}

	c = via(func(q url.Values) { q.Set("refuse", "1") })
	if status, location, _ := get(t, c, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusFound || location != "/login" {
		t.Fatalf("a refusal at the identity source = %d %q", status, location)
	}
	if code, params := refusalOf(t, e, c); code != messages.ErrorIdentitySignInFailed || params["label"] != "Acme ID" || params["source"] != "acme" {
		t.Fatalf("the sign-in page shows %q %v for a refusal at the identity source", code, params)
	}
	// A new sign-in clears it.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if status, _, _ := get(t, c, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusFound {
		t.Fatalf("a new start = %d", status)
	}
	if code, _ := refusalOf(t, e, c); code != "" {
		t.Fatalf("the sign-in page still shows %q after a new start", code)
	}
}

// A module refuses a sign-in only for a source it declared: refusing for
// another module's source is logged and shown as SERVICE_UNAVAILABLE, never as
// the other entry's IDENTITY_SIGN_IN_FAILED with its label.
func TestAModuleCannotRefuseAnotherModulesSource(t *testing.T) {
	first := newFakeIdentity("fakeid", "acme")
	second := newFakeIdentity("otherid", "beta")
	second.sharesFeatures = true
	e := testenv.NewOnDiskConfigured(t, func(cfg *app.Config) {
		cfg.Extensions = app.Extensions{Modules: []app.Module{first, second}}
	})
	c := browser(t)
	c.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
			q := req.URL.Query()
			q.Set("refuse", "1")
			q.Set("refuse_as", "beta")
			req.URL.RawQuery = q.Encode()
		}
		if req.URL.Path == "/" || req.URL.Path == "/login" {
			return http.ErrUseLastResponse
		}
		return nil
	}
	if status, location, _ := get(t, c, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusFound || location != "/login" {
		t.Fatalf("a refusal for another module's source = %d %q", status, location)
	}
	if code, params := refusalOf(t, e, c); code != messages.ErrorServiceUnavailable || len(params) != 0 {
		t.Fatalf("the sign-in page shows %q %v for a refusal of another module's source", code, params)
	}
}

// While the platform is locked or read-only, a connector's sign-in still works
// end to end through the real server: the core's start, the connector's start
// GET and its callback POST are served, since they are marked SignIn, and a
// browser signs in; the module's public POST that is not SignIn is refused
// with the limit's code.
func TestAConnectorSignsInWhileThePlatformIsLimited(t *testing.T) {
	m := newFakeIdentity("fakeid")
	// Another module limits the server: the limiting module's own namespace
	// is served under any limit, so the connector must not be it.
	limiter := newFakeLimiter(featuregate.Full)
	e := testenv.NewOnDiskConfigured(t, func(cfg *app.Config) {
		cfg.Extensions = app.Extensions{Modules: []app.Module{m, &platformOwner{limiter: limiter}}}
	})
	post := func(path string) (int, string) {
		resp, err := http.Post(e.URL()+path, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(string(body))
	}
	for _, c := range []struct {
		access featuregate.Access
		code   string
	}{
		{featuregate.Locked, messages.ErrorPlatformLocked},
		{featuregate.ReadOnly, messages.ErrorPlatformReadOnly},
	} {
		limiter.set(api.PlatformLimit{Access: c.access})
		if status, body := post("/api/v1/x/fakeid/callback"); status != http.StatusNoContent {
			t.Fatalf("%s: the connector's SignIn callback = %d %s", c.access, status, body)
		}
		if status, body := post("/api/v1/x/fakeid/hook"); status != http.StatusForbidden || !strings.Contains(body, c.code) {
			t.Fatalf("%s: a public write that is not SignIn = %d %s, want 403 %s", c.access, status, body, c.code)
		}
		b := browser(t)
		b.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
			if strings.HasSuffix(req.URL.Path, "/x/fakeid/start") {
				q := req.URL.Query()
				q.Set("subject", "corp:"+string(c.access))
				q.Set("username", "user-"+string(c.access))
				req.URL.RawQuery = q.Encode()
			}
			if req.URL.Path == "/" || req.URL.Path == "/login" {
				return http.ErrUseLastResponse
			}
			return nil
		}
		if status, location, body := get(t, b, e.URL()+"/api/v1/auth/sign-in/start?source=acme"); status != http.StatusFound || location != "/" {
			t.Fatalf("%s: sign-in ended at %d %q %s, want the console", c.access, status, location, body)
		}
		if !signedIn(t, e, b) {
			t.Fatalf("%s: the browser has no session after signing in", c.access)
		}
	}
}

// platformOwner is a module that only limits the server, with the limiter a
// test switches.
type platformOwner struct{ limiter *fakeLimiter }

func (*platformOwner) Name() string { return "limits" }
func (o *platformOwner) Init(_ context.Context, h *app.Host) error {
	return h.LimitPlatform(o.limiter)
}
