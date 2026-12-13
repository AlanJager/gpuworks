package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// An event records where its request came from as the access log and the
// login throttle name it (auth.ProxyTrust.ClientAddr): through a listed
// proxy the forwarded client, with the proxy as the peer; through a proxy
// that is not listed, the socket peer, whatever it forwarded; directly, the
// socket peer and no peer column (ADR 0104 decision 1).
func TestAuditEventRecordsTheClientAsTheProxiesSay(t *testing.T) {
	proxies, _ := auth.NewProxyTrust("192.0.2.10", nil)
	rig := newAuditRig(t)
	rig.h = Router(rig.deps, auth.SessionPolicy{Proxies: proxies})
	for _, tc := range []struct {
		name, peer, xff, client, proxy string
	}{
		{"through a listed proxy", "192.0.2.10:41000", "198.51.100.9", "198.51.100.9", "192.0.2.10"},
		{"through a proxy that is not listed", "192.0.2.20:41001", "198.51.100.66", "192.0.2.20", ""},
		{"direct, forging a forwarded address", "203.0.113.5:41002", "198.51.100.77", "203.0.113.5", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := rig.member(fmt.Sprintf("m%d", len(rig.events())))
			req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/disable", u.ID), nil)
			req.RemoteAddr = tc.peer
			req.Header.Set("X-Forwarded-For", tc.xff)
			req.Header.Set("Authorization", "Bearer "+rig.session)
			rec := httptest.NewRecorder()
			rig.h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("disable = %d %s", rec.Code, rec.Body)
			}
			all := rig.events()
			ev := all[len(all)-1]
			if deref(ev.ClientAddr) != tc.client || deref(ev.PeerAddr) != tc.proxy || deref(ev.CredentialRef) != rig.sessionRef() {
				t.Fatalf("client %q peer %q credential %q, want %q %q %q", deref(ev.ClientAddr), deref(ev.PeerAddr), deref(ev.CredentialRef), tc.client, tc.proxy, rig.sessionRef())
			}
			if tc.proxy == "" && ev.PeerAddr != nil {
				t.Fatalf("peer column is %q, want NULL", *ev.PeerAddr)
			}
		})
	}
}

// A platform token's write records the token's prefix as its credential and
// platform_token as the actor kind; no column holds the token, the session
// token or either's hash.
func TestAuditEventNamesAPlatformTokenByItsPrefix(t *testing.T) {
	rig := newAuditRig(t)
	token := rig.mint(store.PlatformTokenWrite)
	prefix := token[:auth.PlatformTokenPrefixLen]
	var row store.PlatformToken
	if err := rig.st.DB().Where("prefix = ?", prefix).First(&row).Error; err != nil {
		t.Fatalf("token prefix %q: %v", prefix, err)
	}
	a := (&apiHandlers{}).auditAs(withIdentity(httptest.NewRequest(http.MethodPost, "/", nil), identity{
		claims: auth.Claims{UserID: rig.adminID, Username: "admin", TenantID: 1}, token: &row,
	}), "nodes.update")
	if a.ActorKind != store.AuditActorPlatformToken || a.CredentialRef != row.Prefix || a.ActorName != "admin" || a.ActorUserID != rig.adminID {
		t.Fatalf("token audit = %+v, want platform_token named by prefix %q", a, row.Prefix)
	}
	for _, secret := range []string{token, row.Hash, rig.session} {
		if strings.Contains(fmt.Sprintf("%+v", a), secret) {
			t.Fatalf("the audit carries a secret %q: %+v", secret, a)
		}
	}
	for _, ev := range rig.events() {
		if s := fmt.Sprintf("%+v %s %s", ev, deref(ev.CredentialRef), deref(ev.RequestID)); strings.Contains(s, token) || strings.Contains(s, row.Hash) {
			t.Fatalf("event %d holds the token or its hash", ev.ID)
		}
	}
}

// A request the assistant sends for its user is on behalf of the assistant;
// the user's own request is on behalf of no one.
func TestAuditOnBehalfOf(t *testing.T) {
	base := withIdentity(httptest.NewRequest(http.MethodPost, "/", nil), identity{claims: auth.Claims{UserID: 1, Username: "admin", TenantID: 1}})
	if got := (&apiHandlers{}).auditAs(base, "nodes.access").OnBehalfOf; got != "" {
		t.Fatalf("the user's own request is on behalf of %q", got)
	}
	assisted := base.WithContext(withAssistantRead(base.Context()))
	if got := (&apiHandlers{}).auditAs(assisted, "nodes.access").OnBehalfOf; got != store.AuditOnBehalfOfAssistant {
		t.Fatalf("the assistant's request is on behalf of %q", got)
	}
}

// A session's write and its event name the same session reference the
// access log does (identity.credentialRef): auth.SessionRef of the token
// hash, never the hash.
func TestAuditEventCredentialIsTheSessionReference(t *testing.T) {
	rig := newAuditRig(t)
	u := rig.member("carol")
	if rec := rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/lock", u.ID), `{"reason":"admin"}`); rec.Code != http.StatusOK {
		t.Fatalf("lock = %d %s", rec.Code, rec.Body)
	}
	claims, err := rig.signer.Verify(rig.session)
	if err != nil {
		t.Fatal(err)
	}
	all := rig.events()
	ev := all[len(all)-1]
	if got := deref(ev.CredentialRef); got != auth.SessionRef(claims.SessionID) || strings.Contains(got, claims.SessionID) || !strings.HasPrefix(got, "s:") {
		t.Fatalf("credential %q, want %q", got, auth.SessionRef(claims.SessionID))
	}
}

// withIdentity is r as managementAuth hands it on for id.
func withIdentity(r *http.Request, id identity) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), identityKey{}, id))
}

// withAssistantRead marks ctx as the assistant's request, as aiReader does.
func withAssistantRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, assistantReadKey{}, true)
}
