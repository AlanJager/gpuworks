package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// flushed is every event after the queue's batch was written.
func (r *auditRig) flushed() []store.AuditEvent {
	r.t.Helper()
	r.st.FlushAuditQueue(context.Background())
	return r.events()
}

// memberSession signs in a member of the default tenant and returns its
// bearer token.
func (r *auditRig) memberSession(name string) (string, *store.User) {
	r.t.Helper()
	u := r.member(name)
	token, err := managementSessionTestToken(r.t, r.st, r.signer, auth.Claims{Username: name, Role: "user"})
	if err != nil {
		r.t.Fatal(err)
	}
	return token, u
}

// The refusals of a write route are recorded through the queue: the role
// ceiling's, a read token's, a session-only route's and a handler's own,
// each as refused with its product code, the object id the path gave, and
// the caller; a 5xx as failed. 401 is not recorded: there is no actor.
func TestAuditMiddlewareRecordsRefusals(t *testing.T) {
	rig := newAuditRig(t)
	member, memberUser := rig.memberSession("mallory")
	readToken := rig.mint(store.PlatformTokenRead)
	writeToken := rig.mint(store.PlatformTokenWrite)
	for _, tc := range []struct {
		name, bearer, method, path, body string
		status                           int
		code, objectID, actor            string
		kind                             string
	}{
		{"role ceiling", member, http.MethodPost, "/api/v1/users/7/disable", "", http.StatusForbidden, ErrorAdministratorRequired, "7", "mallory", store.AuditActorSession},
		{"read token", readToken, http.MethodDelete, "/api/v1/nodes/n-1", "", http.StatusForbidden, ErrorPlatformTokenReadOnly, "n-1", "admin", store.AuditActorPlatformToken},
		{"session only", writeToken, http.MethodPost, "/api/v1/users/7/enable", "", http.StatusForbidden, ErrorPlatformTokenNotAllowed, "7", "admin", store.AuditActorPlatformToken},
		{"handler's own", rig.session, http.MethodPost, "/api/v1/users/999/lock", `{"reason":"admin"}`, http.StatusNotFound, ErrorUserNotFound, "999", "admin", store.AuditActorSession},
		{"validation", rig.session, http.MethodPost, "/api/v1/users/1/lock", `{"reason":"whim"}`, http.StatusBadRequest, ErrorStateReasonInvalid, "1", "admin", store.AuditActorSession},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(rig.flushed())
			rec := rig.do(tc.bearer, tc.method, tc.path, tc.body)
			if rec.Code != tc.status {
				t.Fatalf("%s %s = %d %s, want %d", tc.method, tc.path, rec.Code, rec.Body, tc.status)
			}
			all := rig.flushed()
			if len(all) != before+1 {
				t.Fatalf("%d events, want 1", len(all)-before)
			}
			ev := all[before]
			if ev.Result != store.AuditResultRefused || deref(ev.Code) != tc.code || deref(ev.ObjectID) != tc.objectID || ev.ObjectKind != nil ||
				ev.ActorName != tc.actor || ev.ActorKind != tc.kind || deref(ev.ClientAddr) != "192.0.2.1" || deref(ev.CredentialRef) == "" {
				t.Fatalf("event %+v code %q object %q actor %s/%s", ev, deref(ev.Code), deref(ev.ObjectID), ev.ActorKind, ev.ActorName)
			}
		})
	}
	_ = memberUser
	before := len(rig.flushed())
	if rec := rig.do("", http.MethodPost, "/api/v1/users/7/disable", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d", rec.Code)
	}
	if rec := rig.do(rig.session, http.MethodGet, "/api/v1/users", ""); rec.Code != http.StatusOK {
		t.Fatalf("read = %d", rec.Code)
	}
	if rec := rig.do(rig.session, http.MethodPost, "/api/v1/evaluate", `{}`); rec.Code == 0 {
		t.Fatal("evaluate did not answer")
	}
	if got := len(rig.flushed()); got != before {
		t.Fatalf("an anonymous request, a read or a route without effect appended %d events", got-before)
	}
}

// The handler's product code still reaches the access log's writer, with
// its parameters, through the audit middleware's writer.
func TestAuditMiddlewareHandsTheCodeOnToTheAccessLog(t *testing.T) {
	rig := newAuditRig(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/users/999/lock", strings.NewReader(`{"reason":"admin"}`))
	req.Header.Set("Authorization", "Bearer "+rig.session)
	rec := &paramRecorder{ResponseRecorder: httptest.NewRecorder()}
	before := len(rig.flushed())
	rig.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || rec.code != ErrorUserNotFound || fmt.Sprint(rec.params["id"]) != "999" {
		t.Fatalf("access log noted %q %v for %d", rec.code, rec.params, rec.Code)
	}
	ev := rig.flushed()[before:]
	if len(ev) != 1 || deref(ev[0].Code) != ErrorUserNotFound {
		t.Fatalf("events %+v", ev)
	}
}

type paramRecorder struct {
	*httptest.ResponseRecorder
	code   string
	params map[string]any
}

func (w *paramRecorder) NoteProductError(code string, params map[string]any) {
	w.code, w.params = code, params
}

// A write route that answers 2xx without an event of its own (a route on
// the pending list, or an extension route that appended none) gets a
// route-level ok event: the action, no object kind, the path's id.
func TestAuditMiddlewareRecordsAWriteWithoutItsOwnEvent(t *testing.T) {
	rig := newAuditRig(t, func(d *Deps) { d.Batches = &fakeBatches{batch: dto.Batch{ID: "batch_1", Status: "cancelling"}} })
	before := len(rig.flushed())
	// A route still on auditRoutesPending.
	rec := rig.request(http.MethodPost, "/api/v1/batches/batch_1/cancel", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
	all := rig.flushed()[before:]
	if len(all) != 1 {
		t.Fatalf("%d events, want the route-level one", len(all))
	}
	ev := all[0]
	if ev.Action != auth.ActionBatchesCancel.Name() || ev.Result != store.AuditResultOK || ev.ObjectKind != nil || deref(ev.ObjectID) != "batch_1" || ev.Code != nil {
		t.Fatalf("event %+v", ev)
	}
	assertNoSentinel(t, all)
	// Route-level events of successes are bounded by the writes, not by
	// the actor's rate of refusals: thirty in a row are all kept.
	before = len(rig.flushed())
	for i := 0; i < 30; i++ {
		if rec := rig.request(http.MethodPost, "/api/v1/batches/batch_1/cancel", ""); rec.Code != http.StatusOK {
			t.Fatalf("cancel = %d", rec.Code)
		}
	}
	if got := len(rig.flushed()) - before; got != 30 {
		t.Fatalf("%d of 30 successful writes recorded", got)
	}
	// A write that recorded its own event gets nothing more.
	before = len(rig.flushed())
	u := rig.member("carol")
	if rec := rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/disable", u.ID), ""); rec.Code != http.StatusOK {
		t.Fatalf("disable = %d", rec.Code)
	}
	if got := rig.flushed()[before:]; len(got) != 1 {
		t.Fatalf("%d events after a write that recorded its own, want 1", len(got))
	}
}

// The account events (ADR 0104 decision 4): a password sign-in records
// auth.sign_in on the account with the session it opened, so the session's
// later writes find it by credential_ref; a sign-out auth.sign_out with the
// same session; a password change auth.password. A wrong password of an
// account is refused with INVALID_CREDENTIALS, a disabled account with
// USER_DISABLED, a throttled one with LOGIN_THROTTLED; a name that is no
// account records nothing, and no event holds a password.
func TestAuditAccountEvents(t *testing.T) {
	rig := newAuditRig(t)
	login := func(user, password string) *httptest.ResponseRecorder {
		return rig.do("", http.MethodPost, "/api/v1/auth/login", `{"username":"`+user+`","password":"`+password+`"}`)
	}
	rec := login("admin", "gpuworks-test-password-2026")
	if rec.Code != http.StatusOK {
		t.Fatalf("login = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	all := rig.events()
	signIn := all[len(all)-1]
	claims, err := rig.signer.Verify(out.Token)
	if err != nil {
		t.Fatal(err)
	}
	ref := auth.SessionRef(claims.SessionID)
	if signIn.Action != auth.AuditSignIn || signIn.Result != store.AuditResultOK || deref(signIn.CredentialRef) != ref ||
		deref(signIn.ObjectKind) != store.AuditObjectUser || signIn.ActorName != "admin" || deref(signIn.ClientAddr) != "192.0.2.1" {
		t.Fatalf("sign-in event %+v", signIn)
	}
	u := rig.member("carol")
	if rec := rig.do(out.Token, http.MethodPost, fmt.Sprintf("/api/v1/users/%d/disable", u.ID), ""); rec.Code != http.StatusOK {
		t.Fatalf("disable = %d", rec.Code)
	}
	all = rig.events()
	if write := all[len(all)-1]; deref(write.CredentialRef) != ref {
		t.Fatalf("the write's credential %q is not its sign-in's %q", deref(write.CredentialRef), ref)
	}

	before := len(rig.flushed())
	if rec := login("admin", "wrong-password-1"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password = %d", rec.Code)
	}
	if rec := login("nobody-"+auditSentinel, "x"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown name = %d", rec.Code)
	}
	if err := rig.st.DB().Model(&store.User{}).Where("id = ?", u.ID).Update("password_hash", mustHash(t, "carol-password-2026!")).Error; err != nil {
		t.Fatal(err)
	}
	if rec := login("carol", "carol-password-2026!"); rec.Code != http.StatusForbidden {
		t.Fatalf("disabled account = %d %s", rec.Code, rec.Body)
	}
	all = rig.flushed()
	if len(all) != before+2 {
		t.Fatalf("%d refusal events, want 2 (wrong password, disabled; not the unknown name)", len(all)-before)
	}
	for i, want := range []struct{ name, code string }{{"admin", ErrorInvalidCredentials}, {"carol", ErrorUserDisabled}} {
		ev := all[before+i]
		if ev.Action != auth.AuditSignIn || ev.Result != store.AuditResultRefused || deref(ev.Code) != want.code || ev.ActorName != want.name || ev.CredentialRef != nil {
			t.Fatalf("refusal %d = %+v code %q", i, ev, deref(ev.Code))
		}
	}
	// The account's own display name: an event of the account itself,
	// without the value (ADR 0135 decision 5); the same value again
	// changes nothing and records nothing.
	before = len(rig.events())
	for range 2 {
		if rec := rig.do(out.Token, http.MethodPut, "/api/v1/auth/display-name", `{"display_name":"`+auditSentinel+`"}`); rec.Code != http.StatusOK {
			t.Fatalf("own display name = %d %s", rec.Code, rec.Body)
		}
	}
	all = rig.events()
	if len(all) != before+1 || all[before].Action != auth.AuditDisplayName || all[before].ActorName != "admin" || deref(all[before].CredentialRef) != ref ||
		deref(all[before].ObjectKind) != store.AuditObjectUser || deref(all[before].ObjectName) != "admin" {
		t.Fatalf("own display name events %+v", all[before:])
	}
	assertNoSentinel(t, all)

	before = len(rig.events())
	if rec := rig.do(out.Token, http.MethodPost, "/api/v1/auth/password", `{"current_password":"gpuworks-test-password-2026","new_password":"another-password-2026!"}`); rec.Code != http.StatusOK {
		t.Fatalf("password = %d %s", rec.Code, rec.Body)
	}
	all = rig.events()
	if len(all) != before+1 || all[before].Action != auth.AuditPassword || all[before].ActorName != "admin" || deref(all[before].CredentialRef) != ref {
		t.Fatalf("password events %+v", all[before:])
	}

	// Throttled: carol's name, from an address of its own, so the
	// administrator's sign-in below is not.
	for i := 0; i < 10; i++ {
		rig.doFrom("198.51.100.30:999", "", http.MethodPost, "/api/v1/auth/login", `{"username":"carol","password":"wrong-password-1"}`)
	}
	all = rig.flushed()
	throttled := 0
	for _, ev := range all {
		if deref(ev.Code) == ErrorLoginThrottled {
			throttled++
		}
		if s := fmt.Sprintf("%+v", ev); strings.Contains(s, "wrong-password-1") || strings.Contains(s, "carol-password-2026!") || strings.Contains(s, "gpuworks-test-password-2026") {
			t.Fatalf("event %d holds a password", ev.ID)
		}
	}
	if throttled == 0 {
		t.Fatal("no LOGIN_THROTTLED refusal was recorded")
	}
	assertNoSentinel(t, all)

	// The password change ended the session; sign in again and out.
	rec = login("admin", "another-password-2026!")
	if rec.Code != http.StatusOK {
		t.Fatalf("login = %d", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	claims, _ = rig.signer.Verify(out.Token)
	before = len(rig.events())
	if rec := rig.do(out.Token, http.MethodPost, "/api/v1/auth/logout", ""); rec.Code != http.StatusOK {
		t.Fatalf("logout = %d", rec.Code)
	}
	all = rig.events()
	if len(all) != before+1 || all[before].Action != auth.AuditSignOut || deref(all[before].CredentialRef) != auth.SessionRef(claims.SessionID) || all[before].ActorName != "admin" {
		t.Fatalf("sign-out events %+v", all[before:])
	}
	// Signing out a session that is gone records nothing.
	if rec := rig.do(out.Token, http.MethodPost, "/api/v1/auth/logout", ""); rec.Code != http.StatusOK {
		t.Fatalf("second logout = %d", rec.Code)
	}
	if got := len(rig.events()); got != before+1 {
		t.Fatalf("a second sign-out appended %d events", got-before-1)
	}
}

func mustHash(t *testing.T, password string) string {
	t.Helper()
	h, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// doFrom is do from the socket peer peer.
func (r *auditRig) doFrom(peer, bearer, method, path, body string) *httptest.ResponseRecorder {
	r.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = peer
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	return rec
}

// A write whose handler panics answers 500 through the recoverer and is
// recorded as failed before the panic goes on.
func TestAuditMiddlewareRecordsAPanickingWrite(t *testing.T) {
	rig := newAuditRig(t)
	a := &apiHandlers{d: rig.deps}
	rctx := chi.NewRouteContext()
	rctx.RoutePatterns = []string{"/api/v1/nodes/{uuid}"}
	rctx.URLParams.Add("uuid", "n-1")
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/nodes/n-1", nil)
	req = withIdentity(req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx)),
		identity{claims: auth.Claims{UserID: rig.adminID, Username: "admin", Role: "admin", TenantID: 1}})
	before := len(rig.flushed())
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the panic did not go on")
			}
		}()
		a.auditRequest(httptest.NewRecorder(), req, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	}()
	all := rig.flushed()[before:]
	if len(all) != 1 || all[0].Result != store.AuditResultFailed || deref(all[0].Code) != "INTERNAL_ERROR" || all[0].Action != auth.ActionNodesDelete.Name() || deref(all[0].ObjectID) != "n-1" {
		t.Fatalf("events %+v", all)
	}
}

// A path parameter that is not UTF-8 is stored as valid UTF-8, so the
// platform export of its event still verifies outside the server.
func TestAuditEventOfABinaryPathParameterExportsVerifiably(t *testing.T) {
	rig := newAuditRig(t)
	member, _ := rig.memberSession("mallory")
	for _, path := range []string{"/api/v1/nodes/%FF%FE", "/api/v1/nodes/a%00b"} {
		if rec := rig.do(member, http.MethodDelete, path, ""); rec.Code < 400 {
			t.Fatalf("member delete %s = %d", path, rec.Code)
		}
	}
	rig.flushed()
	rec := rig.do(rig.session, http.MethodGet, "/api/v1/audit-events/export", "")
	if got := rec.Result().Trailer.Get("Gpuworks-Export-Complete"); got != "true" {
		t.Fatalf("export complete trailer = %q", got)
	}
	var lines []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, m)
	}
	if err := verifyExport(lines, nil); err != nil {
		t.Fatalf("export of a binary path parameter: %v", err)
	}
}

// An export whose client is gone (its request context cancelled) still
// appends its audit.read event: only a crash loses an audited read's event.
func TestAuditExportOfAGoneClientIsRecorded(t *testing.T) {
	rig := newAuditRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/audit-events/export", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+rig.session)
	before := len(rig.events())
	rig.h.ServeHTTP(httptest.NewRecorder(), req)
	all := rig.events()[before:]
	if len(all) != 1 || all[0].Action != auth.ActionAuditRead.Name() {
		t.Fatalf("events after an export of a gone client: %+v", all)
	}
}
