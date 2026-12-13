package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The route coverage of the audit events (ADR 0104 decision 2): every core
// write route with an action appends exactly one ok event when its write
// succeeds, in the write's transaction, naming the route's action, the
// object, the actor and the tenant. A route either has a case here, or is
// on one of the closed lists: auditNoEffect (it changes nothing and touches
// nothing outside the server, decision 4), or auditRoutesPending (not
// covered yet; the list only shrinks, budget audit_routes_pending).

// auditSentinel is put in every request's query string and headers, and in
// the bodies of the cases that carry a credential or a secret; it must not
// appear in any column of any event (ADR 0104 decision 1: request bodies,
// query strings, headers, tokens, keys and passwords are never recorded).
const auditSentinel = "sentinel-7f3a9c"

// auditCase makes one write route succeed on rig and says which object its
// event names.
type auditCase struct {
	// do runs the request (through rig.request, which adds the sentinel)
	// after preparing what it needs, and returns the response and the
	// object the event must name.
	do func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject)
}

// auditRig is a router over a fresh store with an administrator signed in.
type auditRig struct {
	*tokenRig
	adminID uint
	// before is how many events there were when the last request was sent:
	// what a case prepared does not count.
	before int
}

func newAuditRig(t *testing.T, with ...func(*Deps)) *auditRig {
	t.Helper()
	rig := newTokenRig(t, with...)
	t.Cleanup(func() { _ = rig.st.Close() })
	admin, ok := rig.st.VerifyUser("admin", "gpuworks-test-password-2026")
	if !ok {
		t.Fatal("no admin")
	}
	return &auditRig{tokenRig: rig, adminID: admin.ID}
}

// request sends method path with body as the administrator's session, with
// the sentinel in the query string and the headers.
func (r *auditRig) request(method, path, body string) *httptest.ResponseRecorder {
	r.t.Helper()
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	req := httptest.NewRequest(method, path+sep+"audit_sentinel="+auditSentinel, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+r.session)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Audit-Sentinel", auditSentinel)
	r.before = len(r.events())
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	return rec
}

// sessionRef is the credential reference of the administrator's session.
func (r *auditRig) sessionRef() string {
	r.t.Helper()
	claims, err := r.signer.Verify(r.session)
	if err != nil {
		r.t.Fatal(err)
	}
	return auth.SessionRef(claims.SessionID)
}

// member creates a member account of the default tenant.
func (r *auditRig) member(name string) *store.User {
	r.t.Helper()
	u := &store.User{TenantID: store.DefaultTenantID, Username: name, Role: "user"}
	if err := r.st.DB().Create(u).Error; err != nil {
		r.t.Fatal(err)
	}
	return u
}

// events is every audit event, oldest first.
func (r *auditRig) events() []store.AuditEvent {
	r.t.Helper()
	var rows []store.AuditEvent
	if err := r.st.DB().Order("id").Find(&rows).Error; err != nil {
		r.t.Fatal(err)
	}
	return rows
}

func userObject(u *store.User) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectUser, ID: fmt.Sprint(u.ID), Name: u.Username, Tenant: u.TenantID}
}

// auditCases are the covered write routes, by "METHOD pattern".
var auditCases = map[string]auditCase{
	"POST /api/v1/users/{id}/disable": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/disable", u.ID), ""), userObject(u)
	}},
	"POST /api/v1/users/{id}/enable": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/enable", u.ID), ""), userObject(u)
	}},
	"POST /api/v1/users/{id}/lock": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/lock", u.ID), `{"reason":"security"}`), userObject(u)
	}},
	"POST /api/v1/users/{id}/unlock": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/unlock", u.ID), ""), userObject(u)
	}},
	"POST /api/v1/users/{id}/revoke-api-keys": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/revoke-api-keys", u.ID), ""), userObject(u)
	}},
	"POST /api/v1/users/{id}/identities": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		// The subject is the identity source's id of a person: never
		// recorded (ADR 0104 decision 1).
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/identities", u.ID), `{"source":"acme","subject":"`+auditSentinel+`"}`), userObject(u)
	}},
	// An audited read (ADR 0104 decision 4): its event, appended after the
	// verification, names the row it started at.
	"POST /api/v1/audit-events/verify": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		return rig.request(http.MethodPost, "/api/v1/audit-events/verify", `{}`), store.AuditObject{Kind: store.AuditObjectAuditEvent, ID: "1"}
	}},
	"DELETE /api/v1/users/{id}/identities/{identityID}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		link, err := rig.st.LinkIdentity(testAudit, u.ID, "acme", auditSentinel)
		if err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/users/%d/identities/%d", u.ID, link.ID), ""), userObject(u)
	}},
}

// writeRoutesWithAction lists every core route that is not a read and names
// an action, as the route inventory prints them ("METHOD pattern").
func writeRoutesWithAction(t *testing.T) map[string]string {
	t.Helper()
	d := Deps{}
	withEveryCoreMount(&d)
	routes, err := RouteInventory(Router(d))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, line := range routes {
		method, rest, _ := strings.Cut(line, " ")
		pattern, tail, _ := strings.Cut(rest, " ")
		switch method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			continue
		}
		action, ok := strings.CutPrefix(strings.Trim(tail, "[]"), "action=")
		if !ok {
			continue
		}
		out[method+" "+pattern] = action
	}
	return out
}

// TestEveryWriteRouteAppendsAuditEvent: each covered write route appends
// exactly one ok event naming its action, object, actor and tenant, with the
// request's client address, credential and id, and nothing of the
// request's body, query or headers; every other write route is on a closed
// list.
//
//	go test -tags tenantguard ./internal/server/api -run TestEveryWriteRouteAppendsAuditEvent
func TestEveryWriteRouteAppendsAuditEvent(t *testing.T) {
	routes := writeRoutesWithAction(t)
	listed := map[string]string{}
	for name, list := range map[string][]string{
		"auditCases":         auditKeys(auditCases),
		"auditNoEffect":      auditKeys(auditNoEffect),
		"auditRoutesPending": auditRoutesPending,
	} {
		for _, route := range list {
			if _, ok := routes[route]; !ok {
				t.Errorf("%s names %q, which is not a write route with an action", name, route)
			}
			if other, ok := listed[route]; ok {
				t.Errorf("%q is on both %s and %s", route, other, name)
			}
			listed[route] = name
		}
	}
	for route := range routes {
		if _, ok := listed[route]; !ok {
			t.Errorf("write route %q has no audit case and is on no list: add a case to auditCases", route)
		}
	}
	for route, reason := range auditNoEffect {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("auditNoEffect %q gives no reason", route)
		}
	}
	for _, route := range auditSortedKeys(auditCases) {
		c := auditCases[route]
		t.Run(route, func(t *testing.T) {
			rig := newAuditRig(t)
			rec, want := c.do(t, rig)
			before := rig.before
			if rec.Code < 200 || rec.Code > 299 {
				t.Fatalf("the write did not succeed: %d %s", rec.Code, rec.Body)
			}
			all := rig.events()
			if len(all) != before+1 {
				t.Fatalf("%d events appended, want 1: %+v", len(all)-before, all[before:])
			}
			assertAuditEvent(t, rig, all[before], routes[route], want)
			assertNoSentinel(t, all)
		})
	}
}

// assertAuditEvent checks ev is the administrator's ok event of action on
// want, sent from the test request's address with its session.
func assertAuditEvent(t *testing.T, rig *auditRig, ev store.AuditEvent, action string, want store.AuditObject) {
	t.Helper()
	tenant := want.Tenant
	if tenant == 0 {
		tenant = store.DefaultTenantID
	}
	got := []any{ev.Action, ev.Result, ev.Code, ev.TenantID, ev.ActorKind, actorUserText(ev.ActorUserID), ev.ActorName,
		deref(ev.ObjectKind), deref(ev.ObjectID), deref(ev.ObjectName), deref(ev.ClientAddr), ev.PeerAddr, deref(ev.CredentialRef), ev.OnBehalfOf}
	exp := []any{action, store.AuditResultOK, (*string)(nil), tenant, store.AuditActorSession, fmt.Sprint(rig.adminID), "admin",
		want.Kind, want.ID, want.Name, "192.0.2.1", (*string)(nil), rig.sessionRef(), (*string)(nil)}
	if !reflect.DeepEqual(got, exp) {
		t.Fatalf("event\n got %v\nwant %v", got, exp)
	}
	if ev.RequestID == nil || *ev.RequestID == "" {
		t.Fatal("the event has no request id")
	}
}

// assertNoSentinel fails when the sentinel appears in any column of any
// event.
func assertNoSentinel(t *testing.T, events []store.AuditEvent) {
	t.Helper()
	for _, ev := range events {
		if s := fmt.Sprintf("%+v", ev); strings.Contains(s, auditSentinel) {
			t.Fatalf("event %d records the request's sentinel: %s", ev.ID, s)
		}
		for _, p := range []*string{ev.OnBehalfOf, ev.ObjectKind, ev.ObjectID, ev.ObjectName, ev.Code, ev.RequestID, ev.ClientAddr, ev.PeerAddr, ev.CredentialRef} {
			if p != nil && strings.Contains(*p, auditSentinel) {
				t.Fatalf("event %d records the request's sentinel", ev.ID)
			}
		}
	}
}

func actorUserText(p *uint) string {
	if p == nil {
		return ""
	}
	return fmt.Sprint(*p)
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func auditKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func auditSortedKeys[V any](m map[string]V) []string {
	out := auditKeys(m)
	sort.Strings(out)
	return out
}
