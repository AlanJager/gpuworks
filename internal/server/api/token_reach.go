package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/aihelper"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// tokenReach is a platform token's reach (auth.ActionReach): its scope
// takes an action when it may make every route of the action, judged as
// tokensWithinScope judges the route of a request - the most a core
// action's routes do (actionEffect), and for an extension's action the most
// its mounted routes do (extensionEffects).
type tokenReach struct {
	token *store.PlatformToken
	// extensions is what each extension action's routes do at most, by
	// "<extension> <action>", built once when the router mounts the
	// extensions and only read afterwards.
	extensions map[string]aihelper.Effect
}

// newTokenReach is token's reach, or nil for a token that reaches all its
// user may (a write token) and for no token at all.
func newTokenReach(token *store.PlatformToken, extensions map[string]aihelper.Effect) auth.ActionReach {
	if token == nil || token.Scope == store.PlatformTokenWrite {
		return nil
	}
	return &tokenReach{token: token, extensions: extensions}
}

func (r *tokenReach) Takes(a auth.Action) bool { return tokenMayTake(r.token, a) }

// TakesExtension answers an action no mounted route takes - a dynamic
// plugin's, whose handler never sees the claims, or a name the extension
// misspelled - as irreversible, as routeEffect answers an unlisted route:
// a scope never reaches further because a route was not found.
func (r *tokenReach) TakesExtension(extension, action string) bool {
	e, ok := r.extensions[extensionActionKey(extension, action)]
	if !ok {
		e = effectIrreversible
	}
	return tokenAllows(r.token, e)
}

func extensionActionKey(extension, action string) string { return extension + " " + action }

// noteExtensionEffect records what extension's route spec does for the
// reach of its action: the most of its routes, as the token rule judges
// each (routeEffect on the full pattern).
func noteExtensionEffect(effects map[string]aihelper.Effect, extension string, spec RouteSpec) {
	rank := map[aihelper.Effect]int{effectRead: 0, effectRecoverable: 1, effectIrreversible: 2}
	key := extensionActionKey(extension, extensionRouteAction(extension, spec))
	e := routeEffect(spec.Method, "/api/v1"+spec.Pattern, nil)
	if cur, ok := effects[key]; !ok || rank[e] > rank[cur] {
		effects[key] = e
	}
}

// canRequest projects the current management identity onto a DTO's action
// fields (ADR 0101 decision 11): whether it is offered act, a write, now -
// the role, the restrictions and the token's scope (auth.Claims.Offers).
// The route of the write checks the identity again when it is called.
func canRequest(r *http.Request, act auth.Action) bool {
	id, ok := r.Context().Value(identityKey{}).(identity)
	return ok && id.claims.Offers(act) && !isAssistantRead(r)
}

// offersCredential reports whether the caller is offered act, an action
// that hands out a credential, so that an answer may carry it: the claims'
// Offers - the role, the restrictions and the token's reach - and never the
// assistant's read. The claims are the request's identity, read again when
// a handler runs without the management middleware.
func (a *apiHandlers) offersCredential(r *http.Request, act auth.Action) bool {
	claims, ok := a.claimsFromRequest(r)
	return ok && claims.Offers(act) && !isAssistantRead(r)
}

// enrollmentOffered reports whether the caller is offered a cluster's
// enrollment token in an answer: offered clusters.manage, whose credential
// reads are irreversible (credentialReads), so a write token or a login
// session, never a read or a recoverable token, nor the assistant.
func (a *apiHandlers) enrollmentOffered(r *http.Request) bool {
	return a.offersCredential(r, auth.ActionClustersManage)
}
