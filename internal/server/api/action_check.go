package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// administratorRequired is the refusal of an action whose only missing part
// is the level: the action is an administrator's and the caller is not one.
var administratorRequired = productError(ErrorAdministratorRequired, "administrator role required", nil)

// actionNotAllowed is the refusal of action (of extension, for an
// extension's action) outside the caller's ceiling. A route's is built with
// the route.
func actionNotAllowed(action, extension string) error {
	params := map[string]any{"action": action}
	if extension != "" {
		params["extension"] = extension
	}
	return productError(ErrorActionNotAllowed, "this action is not allowed to the caller", params)
}

// ceilingGuard lets a request through when an action of scope and level is
// within its caller's role ceiling (auth.RoleCeiling), reading the identity
// managementAuth resolved. A missing level is answered 403
// ADMINISTRATOR_REQUIRED, as before actions existed; anything else 403 with
// refusal(r), ACTION_NOT_ALLOWED. It stands where the administrator check
// stood before actions: after authentication and the token rules, right
// before the handler.
func ceilingGuard(scope auth.ActionScope, level auth.ActionLevel, refusal func(*http.Request) error, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := r.Context().Value(identityKey{}).(identity)
		if !ok {
			writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
			return
		}
		switch auth.RoleCeiling(id.claims.Role, id.claims.InDefaultTenant(), scope, level) {
		case auth.CeilingAllows:
			next.ServeHTTP(w, r)
		case auth.CeilingAdministratorRequired:
			writeErr(w, http.StatusForbidden, administratorRequired)
		default:
			writeErr(w, http.StatusForbidden, refusal(r))
		}
	})
}

// actionGuard is ceilingGuard for core action act.
func actionGuard(act auth.Action, next http.Handler) http.Handler {
	refusal := actionNotAllowed(act.Name(), "")
	return ceilingGuard(act.Scope(), act.Level(), func(*http.Request) error { return refusal }, next)
}

// withRouteAction binds the core route method pattern (the full pattern,
// as the route inventory prints it) to the check of its action. A route on
// the list of routes without an action is served as it is; a route on
// neither list is a programming error, refused when the router is built.
// Only the /api/v1 routes are registered through it: the routes outside
// /api/v1 read no management identity and are all on the list, which
// TestEveryCoreRouteNamesAnActionOrTakesNone holds them to.
func withRouteAction(method, pattern string, h http.Handler) http.Handler {
	if act, ok := coreRouteAction(method, pattern); ok {
		return actionGuard(act, h)
	}
	if routeTakesNoAction(method, pattern) {
		return h
	}
	panic("api: core route " + method + " " + pattern + " names no action; add it to coreRouteActions (route_actions_table.go)")
}

// requireAction is the check of a second action a handler needs for part
// of a request (ADR 0101 decision 4), writing the refusal itself. It reads
// the identity managementAuth resolved, or authenticates when the handler
// is reached without it.
func (a *apiHandlers) requireAction(w http.ResponseWriter, r *http.Request, act auth.Action) bool {
	id, ok := r.Context().Value(identityKey{}).(identity)
	if !ok {
		var err error
		if id, err = a.authenticateIdentity(r); err != nil {
			a.writeManagementAuthError(w, err)
			return false
		}
	}
	return writeCeilingRefusal(w, id.claims.Ceiling(act), act)
}

// writeCeilingRefusal writes the refusal of ceiling's answer for act and
// reports whether it allows.
func writeCeilingRefusal(w http.ResponseWriter, ceiling auth.Ceiling, act auth.Action) bool {
	switch ceiling {
	case auth.CeilingAllows:
		return true
	case auth.CeilingAdministratorRequired:
		writeErr(w, http.StatusForbidden, administratorRequired)
	default:
		writeErr(w, http.StatusForbidden, actionNotAllowed(act.Name(), ""))
	}
	return false
}

// canRequest projects the current management identity onto a DTO's action
// fields (ADR 0101 decision 11): whether it may take act, a write, now.
// The route of the write checks the identity again when it is called.
func canRequest(r *http.Request, act auth.Action) bool {
	id, ok := r.Context().Value(identityKey{}).(identity)
	return ok && id.claims.May(act) && tokenAllowsWrite(id.token) && !isAssistantRead(r)
}

// coreRoutes registers core routes under prefix, binding each to the check
// of its action (withRouteAction) where its handler is: after every
// middleware the route is registered with.
type coreRoutes struct {
	chi.Router
	prefix string
}

func (c coreRoutes) bind(method, pattern string, h http.Handler) http.Handler {
	return withRouteAction(method, c.prefix+pattern, h)
}

func (c coreRoutes) Get(p string, h http.HandlerFunc) {
	c.Router.Method(http.MethodGet, p, c.bind(http.MethodGet, p, h))
}

func (c coreRoutes) Post(p string, h http.HandlerFunc) {
	c.Router.Method(http.MethodPost, p, c.bind(http.MethodPost, p, h))
}

func (c coreRoutes) Put(p string, h http.HandlerFunc) {
	c.Router.Method(http.MethodPut, p, c.bind(http.MethodPut, p, h))
}

func (c coreRoutes) Patch(p string, h http.HandlerFunc) {
	c.Router.Method(http.MethodPatch, p, c.bind(http.MethodPatch, p, h))
}

func (c coreRoutes) Delete(p string, h http.HandlerFunc) {
	c.Router.Method(http.MethodDelete, p, c.bind(http.MethodDelete, p, h))
}

func (c coreRoutes) Method(method, p string, h http.Handler) {
	c.Router.Method(method, p, c.bind(method, p, h))
}

func (c coreRoutes) MethodFunc(method, p string, h http.HandlerFunc) { c.Method(method, p, h) }

// Handle mounts h for every method: its action is the "*" entry.
func (c coreRoutes) Handle(p string, h http.Handler) { c.Router.Handle(p, c.bind("*", p, h)) }

func (c coreRoutes) HandleFunc(p string, h http.HandlerFunc) { c.Handle(p, h) }

func (c coreRoutes) With(middlewares ...func(http.Handler) http.Handler) chi.Router {
	return coreRoutes{Router: c.Router.With(middlewares...), prefix: c.prefix}
}

func (c coreRoutes) Group(fn func(chi.Router)) chi.Router {
	return c.Router.Group(func(r chi.Router) { fn(coreRoutes{Router: r, prefix: c.prefix}) })
}

func (c coreRoutes) Route(string, func(chi.Router)) chi.Router {
	panic("api: a core route group is mounted with its full prefix, not Route")
}

func (c coreRoutes) Mount(string, http.Handler) {
	panic("api: a core route is registered with its method, not Mount")
}

// The other methods' shorthands bind as Method does.
func (c coreRoutes) Connect(p string, h http.HandlerFunc) { c.Method(http.MethodConnect, p, h) }
func (c coreRoutes) Head(p string, h http.HandlerFunc)    { c.Method(http.MethodHead, p, h) }
func (c coreRoutes) Options(p string, h http.HandlerFunc) { c.Method(http.MethodOptions, p, h) }
func (c coreRoutes) Trace(p string, h http.HandlerFunc)   { c.Method(http.MethodTrace, p, h) }
