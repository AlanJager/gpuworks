package api

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// testAudit is the store.Audit this package's fixtures write with: an
// administrator's session in the default tenant.
var testAudit = store.Audit{Tenant: store.DefaultTenantID, ActorKind: store.AuditActorSession, ActorUserID: 1, ActorName: "admin", Action: "users.manage", RequestID: "rtest-1"}

// asAdminOn is r as the router hands it to the handler of the core route
// method pattern after managementAuth: an administrator's identity, and the
// route's pattern on its routing context (its URL parameters kept), so a
// handler called directly records its audit event as it does when served.
func asAdminOn(r *http.Request, pattern string) *http.Request {
	r = onRoute(r, pattern)
	return r.WithContext(context.WithValue(r.Context(), identityKey{}, identity{claims: auth.Claims{UserID: 1, Username: "admin", Role: "admin", TenantID: 1, SessionID: "test-session"}}))
}

// onRoute is r with the core route pattern on its routing context (its URL
// parameters kept) and its identity left as it is: asAdminOn for a test
// that names its own caller.
func onRoute(r *http.Request, pattern string) *http.Request {
	rctx, _ := r.Context().Value(chi.RouteCtxKey).(*chi.Context)
	if rctx == nil {
		rctx = chi.NewRouteContext()
	}
	rctx.RoutePatterns = append(rctx.RoutePatterns, pattern)
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
}

// asMemberOn is asAdminOn for member 2 of the default tenant.
func asMemberOn(r *http.Request, pattern string) *http.Request {
	r = asAdminOn(r, pattern)
	return r.WithContext(context.WithValue(r.Context(), identityKey{}, identity{claims: auth.Claims{UserID: 2, Username: "user", Role: "user", TenantID: 1, SessionID: "test-session-2"}}))
}

// asAdmin is middleware that serves every request as asAdminOn does for
// the pattern chi matched.
func asAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{},
			identity{claims: auth.Claims{UserID: 1, Username: "admin", Role: "admin", TenantID: 1, SessionID: "test-session"}})))
	})
}
