package api

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// auditMarkKey carries the request's store.AuditMark, set by managementAuth.
type auditMarkKey struct{}

// withAuditMark is r with a new audit mark.
func withAuditMark(r *http.Request) (*http.Request, *store.AuditMark) {
	m := store.NewAuditMark()
	return r.WithContext(context.WithValue(r.Context(), auditMarkKey{}, m)), m
}

// auditMarkOf is r's mark, or a new one for a request managementAuth did not
// see (a sign-in): the store needs one to announce the events it commits.
func auditMarkOf(r *http.Request) *store.AuditMark {
	if m, ok := r.Context().Value(auditMarkKey{}).(*store.AuditMark); ok && m != nil {
		return m
	}
	return store.NewAuditMark()
}

// routeActionName is the action of the core route r was routed to (ADR
// 0101): the name coreRouteActions gives its method and full pattern.
// Empty for a route without an action.
func routeActionName(r *http.Request) string {
	rctx := chi.RouteContext(r.Context())
	if rctx == nil {
		return ""
	}
	if act, ok := coreRouteAction(r.Method, rctx.RoutePattern()); ok {
		return act.Name()
	}
	return ""
}

// audit is the store.Audit of the management request r (ADR 0104 decision
// 2): who the identity managementAuth resolved is, the route's action, the
// request id the access log names the request by, the client address as
// the trusted proxies say (the login throttle's and the access log's
// auth.ProxyTrust.ClientAddr), the socket peer when it differs, and the
// credential's reference (identity.credentialRef, the access log's
// credential). A request the assistant sends for its user is on behalf of
// the assistant.
func (a *apiHandlers) audit(r *http.Request) store.Audit {
	return a.auditAs(r, routeActionName(r))
}

// auditAs is audit with action in place of the route's.
func (a *apiHandlers) auditAs(r *http.Request, action string) store.Audit {
	id, _ := r.Context().Value(identityKey{}).(identity)
	out := store.Audit{
		Tenant:      store.TenantID(id.claims.TenantID),
		ActorKind:   store.AuditActorSession,
		ActorUserID: id.claims.UserID,
		ActorName:   id.claims.Username,
		Action:      action,
		RequestID:   middleware.GetReqID(r.Context()),
		Mark:        auditMarkOf(r),
	}
	if out.Tenant == 0 {
		out.Tenant = store.DefaultTenantID
	}
	if id.token != nil {
		out.ActorKind = store.AuditActorPlatformToken
	}
	out.ClientAddr, out.PeerAddr = a.clientAndPeer(r)
	out.CredentialRef = id.credentialRef()
	if isAssistantRead(r) {
		out.OnBehalfOf = store.AuditOnBehalfOfAssistant
	}
	return out
}

// clientAndPeer is where r came from as the access log names it: the client
// (auth.ProxyTrust.ClientAddr) and the socket peer when it is not the client
// (the request came through a trusted proxy), else "".
func (a *apiHandlers) clientAndPeer(r *http.Request) (client, peer string) {
	client = a.sessionPolicy.Proxies.ClientAddr(r)
	if p := auth.PeerAddr(r); p != client {
		peer = p
	}
	return client, peer
}

// signInAudit is the audit of a sign-in by u from r (ADR 0104 decision 4):
// u's session, in u's tenant, under the audit-only action auth.sign_in. The
// store adds the reference of the session the sign-in opens.
func (a *apiHandlers) signInAudit(r *http.Request, u *store.User) store.Audit {
	out := store.Audit{
		Tenant: u.TenantID, ActorKind: store.AuditActorSession, ActorUserID: u.ID, ActorName: u.Username,
		Action: auth.AuditSignIn, RequestID: middleware.GetReqID(r.Context()), Mark: auditMarkOf(r),
	}
	out.ClientAddr, out.PeerAddr = a.clientAndPeer(r)
	return out
}

// signInRefused queues the refused event of a password sign-in of the
// account u with code (INVALID_CREDENTIALS, USER_DISABLED, ACCOUNT_LOCKED or
// LOGIN_THROTTLED). Only an account that exists is recorded: a name that is
// no account may be a password typed into the wrong field (ADR 0104
// decision 4). There is no session, so no credential.
func (a *apiHandlers) signInRefused(r *http.Request, u *store.User, code string) {
	if u == nil || a.d.Store == nil {
		return
	}
	a.d.Store.QueueAudit(a.signInAudit(r, u), store.AuditObject{Kind: store.AuditObjectUser, ID: store.AuditObjectID(u.ID), Name: u.Username, Tenant: u.TenantID},
		store.AuditResultRefused, code)
}

// signOutAudit is the audit of a sign-out from r; the store names the
// session's account and the session.
func (a *apiHandlers) signOutAudit(r *http.Request) store.Audit {
	out := store.Audit{Action: auth.AuditSignOut, RequestID: middleware.GetReqID(r.Context()), Mark: auditMarkOf(r)}
	out.ClientAddr, out.PeerAddr = a.clientAndPeer(r)
	return out
}
