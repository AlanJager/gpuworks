package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// signInRig is a router with one sign-in entry, and the finisher it hands
// the modules.
func signInRig(t *testing.T, red fakeRedeemer) (http.Handler, SignInFinisher) {
	t.Helper()
	var finish SignInFinisher
	gate := mustGate(t, nil, featuregate.Feature{Key: "fake.things"})
	h := Router(Deps{Extensions: ExtensionDeps{Features: gate, Accounts: red, Finish: &finish,
		Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
			{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Community: true, SignIn: true}}}},
		SignIns: []SignInOption{{Source: "acme", Label: "Acme ID", Start: "/x/fake/start", Module: "fake"}}}})
	if finish == nil {
		t.Fatal("the router handed no finisher")
	}
	return h, finish
}

// optionsWith answers the sign-in options body a browser holding c gets.
func optionsWith(h http.Handler, c *http.Cookie) string {
	req := httptestRequest(http.MethodGet, "/api/v1/auth/sign-in-options", "")
	if c != nil {
		req.AddCookie(c)
	}
	return strings.TrimSpace(serve(h, req).Body.String())
}

// signedRefusal is a refusal cookie value signed with key, as the server
// would make it, for a code the test chooses.
func signedRefusal(key []byte, v signInRefusalValue) string {
	body, _ := json.Marshal(v)
	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	return base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// The finisher sends a ticket to the core's completion, and a refusal to the
// sign-in page with no query: the refusal, params and all, is in a one-time
// cookie the options read back, and stay readable on a second read.
func TestTheFinisherSendsATicketOnAndARefusalToTheSignInPage(t *testing.T) {
	h, finish := signInRig(t, fakeRedeemer{})
	rec := httptest.NewRecorder()
	finish(rec, httptestRequest(http.MethodGet, "/api/v1/x/fake/callback", ""), "acme", messages.SignInOutcome{Ticket: "t+1"})
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/api/v1/auth/complete?ticket=t%2B1" || refusalCookie(rec) != nil {
		t.Fatalf("a ticket = %d %q %q", rec.Code, rec.Header().Get("Location"), rec.Header().Values("Set-Cookie"))
	}

	rec = httptest.NewRecorder()
	finish(rec, httptestRequest(http.MethodGet, "/api/v1/x/fake/callback", ""), "acme",
		messages.SignInOutcome{Refusal: messages.ErrorIdentityUsernameTaken, Params: map[string]any{"username": "alice"}})
	c := refusalCookie(rec)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" || c == nil || !c.HttpOnly ||
		c.SameSite != http.SameSiteLaxMode || c.Path != "/api/v1/auth" || c.MaxAge != 60 {
		t.Fatalf("a refusal = %d %q, cookie %+v", rec.Code, rec.Header().Get("Location"), c)
	}
	want := `{"local_password":"all","password_form":"shown","entries":[{"source":"acme","label":"Acme ID","url":"/api/v1/auth/sign-in/start?source=acme"}],` +
		`"refusal":{"code":"IDENTITY_USERNAME_TAKEN","params":{"username":"alice"},"message":"another account already has this username"}}`
	if got := optionsWith(h, c); got != want {
		t.Fatalf("options with the refusal = %s\nwant %s", got, want)
	}
	if got := optionsWith(h, c); got != want {
		t.Fatalf("a second read of the options = %s, want the refusal still there", got)
	}
	// Reading never clears it.
	req := httptestRequest(http.MethodGet, "/api/v1/auth/sign-in-options", "")
	req.AddCookie(c)
	if got := serve(h, req).Header().Values("Set-Cookie"); len(got) != 0 {
		t.Fatalf("reading the options set cookies %q", got)
	}

	// A refusal outside the closed set, or an error, is shown as
	// SERVICE_UNAVAILABLE without params.
	rec = httptest.NewRecorder()
	finish(rec, httptestRequest(http.MethodGet, "/api/v1/x/fake/callback", ""), "acme",
		messages.SignInOutcome{Refusal: messages.ErrorExternalIdentityInvalid, Params: map[string]any{"x": "y"}, Err: errors.New("bad profile")})
	// SERVICE_UNAVAILABLE carries no English detail: the console shows its
	// own text for the generic code.
	if got := optionsWith(h, refusalCookie(rec)); !strings.HasSuffix(got, `"refusal":{"code":"SERVICE_UNAVAILABLE","message":""}}`) {
		t.Fatalf("an out-of-set refusal = %s", got)
	}

	// The longest params the core accepts round-trip intact: a 64-rune label
	// and a 64-rune username in a script of three bytes a rune.
	label, username := strings.Repeat("钉", 64), strings.Repeat("张", 64)
	rec = httptest.NewRecorder()
	finish(rec, httptestRequest(http.MethodGet, "/api/v1/x/fake/callback", ""), "acme",
		messages.SignInOutcome{Refusal: messages.ErrorIdentitySignInFailed, Params: map[string]any{"source": "acme", "label": label}})
	if got := optionsWith(h, refusalCookie(rec)); !strings.Contains(got, `"label":"`+label+`"`) {
		t.Fatalf("a 64-rune label = %s", got)
	}
	rec = httptest.NewRecorder()
	finish(rec, httptestRequest(http.MethodGet, "/api/v1/x/fake/callback", ""), "acme",
		messages.SignInOutcome{Refusal: messages.ErrorIdentityUsernameTaken, Params: map[string]any{"username": username}})
	if got := optionsWith(h, refusalCookie(rec)); !strings.Contains(got, `"username":"`+username+`"`) {
		t.Fatalf("a 64-rune username = %s", got)
	}
}

// A refusal cookie is believed only with this server's signature, a code in
// the closed set and a time to live left; anything else reads as no refusal.
func TestARefusalCookieIsBelievedOnlyWhenTheServerSignedIt(t *testing.T) {
	h, _ := signInRig(t, fakeRedeemer{})
	none := `{"local_password":"all","password_form":"shown","entries":[{"source":"acme","label":"Acme ID","url":"/api/v1/auth/sign-in/start?source=acme"}]}`
	live := time.Now().Add(time.Minute).Unix()
	for name, value := range map[string]string{
		"another key":   signedRefusal([]byte("k"), signInRefusalValue{Code: messages.ErrorUserDisabled, Expires: live}),
		"out of set":    signedRefusal([]byte("r"), signInRefusalValue{Code: messages.ErrorExternalIdentityInvalid, Expires: live}),
		"expired":       signedRefusal([]byte("r"), signInRefusalValue{Code: messages.ErrorUserDisabled, Expires: time.Now().Add(-time.Second).Unix()}),
		"no signature":  base64.RawURLEncoding.EncodeToString([]byte(`{"c":"USER_DISABLED","e":9999999999}`)),
		"bad signature": base64.RawURLEncoding.EncodeToString([]byte(`{"c":"USER_DISABLED","e":9999999999}`)) + ".AAAA",
		"garbage":       "....",
	} {
		if got := optionsWith(h, &http.Cookie{Name: signInRefusalCookie, Value: value}); got != none {
			t.Errorf("%s = %s, want no refusal", name, got)
		}
	}
	good := signedRefusal([]byte("r"), signInRefusalValue{Code: messages.ErrorUserDisabled, Expires: live})
	if got := optionsWith(h, &http.Cookie{Name: signInRefusalCookie, Value: good}); !strings.Contains(got, `"refusal":{"code":"USER_DISABLED"`) {
		t.Fatalf("a cookie the server signed = %s", got)
	}
}

// The next start and a session clear the refusal cookie: a new sign-in, or a
// successful one, leaves nothing for the page to show.
func TestAStartAndASessionClearTheRefusal(t *testing.T) {
	clears := func(rec *httptest.ResponseRecorder) bool {
		for _, c := range rec.Result().Cookies() {
			if c.Name == signInRefusalCookie && c.MaxAge < 0 {
				return true
			}
		}
		return false
	}
	held := &http.Cookie{Name: signInRefusalCookie, Value: signedRefusal([]byte("r"),
		signInRefusalValue{Code: messages.ErrorUserDisabled, Expires: time.Now().Add(time.Minute).Unix()})}

	h, _ := signInRig(t, fakeRedeemer{})
	req := httptestRequest(http.MethodGet, "/api/v1/auth/sign-in/start?source=acme", "")
	req.AddCookie(held)
	if rec := serve(h, req); rec.Code != http.StatusFound || !clears(rec) {
		t.Fatalf("a start = %d, cookies %q, want the refusal cleared", rec.Code, rec.Header().Values("Set-Cookie"))
	}

	var admin *store.User
	rig := newTokenRig(t, func(d *Deps) {
		admin, _ = d.Store.VerifyUser("admin", "gpuworks-test-password-2026")
		d.Extensions = ExtensionDeps{Features: mustGate(t, nil), Accounts: fakeRedeemer{user: admin},
			Extensions: []Extension{fakeExtension{name: "fake", routes: []RouteSpec{
				{Method: http.MethodGet, Pattern: "/x/fake/start", Access: AccessPublic, Community: true, SignIn: true}}}},
			SignIns: []SignInOption{{Source: "acme", Label: "Acme ID", Start: "/x/fake/start", Module: "fake"}}}
	})
	login := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"gpuworks-test-password-2026"}`))
	login.Header.Set("Content-Type", "application/json")
	login.AddCookie(held)
	if rec := serve(rig.h, login); rec.Code != http.StatusOK || !clears(rec) {
		t.Fatalf("a password sign-in = %d, cookies %q, want the refusal cleared", rec.Code, rec.Header().Values("Set-Cookie"))
	}
	complete := httptestRequest(http.MethodGet, "/api/v1/auth/complete?ticket=t", "")
	complete.AddCookie(&http.Cookie{Name: signInBindingCookie, Value: "acme.b"})
	complete.AddCookie(held)
	if rec := serve(rig.h, complete); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/" || !clears(rec) {
		t.Fatalf("a completion = %d %q, cookies %q, want the refusal cleared", rec.Code, rec.Header().Get("Location"), rec.Header().Values("Set-Cookie"))
	}
}
