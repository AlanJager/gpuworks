package api

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Extension routes with AccessPublic: no authentication, a token bucket per
// client address, as public plugin routes have (dynamic_extension_rate.go).

// notePublic records a public route at mount time.
func (a *apiHandlers) notePublic(spec RouteSpec) {
	if a.publicSpecs == nil {
		a.publicSpecs, a.publicGets = map[string]RouteSpec{}, map[string]RouteSpec{}
	}
	a.ensurePublicLimits()
	a.publicSpecs[spec.Method+" /api/v1"+spec.Pattern] = spec
	if spec.Method == http.MethodGet {
		a.publicGets[spec.Pattern] = spec
	}
}

// ownedBy reports whether pattern is in module's route namespace.
func ownedBy(module, pattern string) bool {
	return pattern == "/x/"+module || strings.HasPrefix(pattern, "/x/"+module+"/")
}

// ensurePublicLimits makes the per-address limiter the public routes share.
func (a *apiHandlers) ensurePublicLimits() {
	if a.publicLimits == nil {
		a.publicLimits = newPublicLimiter(publicLimiterCapacity)
	}
}

// publicRouteLimit serves h within the route's rate per client address.
func (a *apiHandlers) publicRouteLimit(spec RouteSpec, h http.Handler) http.Handler {
	return a.publicLimit("module "+spec.Method+" "+spec.Pattern, h)
}

// publicLimit serves h within the default public rate per client address,
// counted under key.
func (a *apiHandlers) publicLimit(key string, h http.Handler) http.Handler {
	a.ensurePublicLimits()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if wait := a.publicLimits.takeKey(key, 0, 0, a.loginClientIP(r), time.Now().UTC()); wait > 0 {
			retryAfter(w, int((wait+time.Second-1)/time.Second))
			writeProductError(w, http.StatusTooManyRequests, messages.ErrorTooManyRequests, "too many requests to this route; try again later", nil)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// signInModuleRoute reports whether the route is one a sign-in entry
// declared: its start or one of its callbacks. Those are the only module
// routes served under a platform limit, since they are how a browser signs
// in; a module's other public routes follow the limit like any route.
func (a *apiHandlers) signInModuleRoute(method, pattern string) bool {
	return a.signInRouteSet[method+" "+pattern]
}

// checkSignIns refuses a sign-in entry whose start is not one of its module's
// public GET routes, or whose callback is not one of its module's public
// routes; Router runs it once the extensions are mounted.
func (a *apiHandlers) checkSignIns() {
	seen := map[string]bool{}
	a.signInRouteSet = map[string]bool{}
	for _, o := range a.d.Extensions.SignIns {
		if seen[o.Source] {
			panic(fmt.Sprintf("api: identity source %s offers a sign-in twice", o.Source))
		}
		seen[o.Source] = true
		if _, ok := a.publicGets[o.Start]; !ok {
			panic(fmt.Sprintf("api: extension %s: the sign-in entry of %s starts at %s, which is not one of its AccessPublic GET routes", o.Module, o.Source, o.Start))
		}
		a.signInRouteSet[http.MethodGet+" /api/v1"+o.Start] = true
		for _, c := range o.Callbacks {
			key := c.Method + " /api/v1" + c.Pattern
			if _, ok := a.publicSpecs[key]; !ok || !ownedBy(o.Module, c.Pattern) {
				panic(fmt.Sprintf("api: extension %s: the sign-in entry of %s names callback %s %s, which is not one of its AccessPublic routes", o.Module, o.Source, c.Method, c.Pattern))
			}
			a.signInRouteSet[key] = true
		}
	}
	if len(a.d.Extensions.SignIns) > 0 && a.d.Extensions.Accounts == nil {
		panic("api: sign-in entries without an account redeemer")
	}
}
