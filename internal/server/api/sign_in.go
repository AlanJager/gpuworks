package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/usagereport"
)

// Sign-in through an identity connector (ADR 0085 decision 3). The browser
// starts at the core, which binds the sign-in to it with a one-time cookie
// and hands the connector a handle derived from the binding; the connector
// gets a ticket bound to that handle and sends the browser back to the core,
// which redeems the ticket only in the browser that holds the binding.

// SignInOption is a sign-in entry an extension offers (app.Host.OfferSignIn):
// Start is one of its AccessPublic GET routes, relative to /api/v1, and the
// entry follows that route's feature.
type SignInOption struct {
	Source string
	Label  string
	Icon   string
	Start  string
	// Callbacks are the module's other AccessPublic routes a sign-in passes
	// through, such as the route an identity source returns to. With Start
	// they are the only module routes served while the platform is limited.
	Callbacks []SignInRoute
	Module    string
}

// SignInRoute names one route by method and pattern (relative to /api/v1).
type SignInRoute struct {
	Method  string
	Pattern string
}

// SignInRedeemer redeems a sign-in ticket for its account, answers the key
// that derives browser-binding handles, and names the codes a connector's
// sign-in refusal can carry that the sign-in page may show.
type SignInRedeemer interface {
	RedeemSignInTicket(ticket, source, handle string) (*store.User, error)
	BindingKey() []byte
	SignInRefusals() []string
}

const (
	// signInBindingCookie holds the browser binding of a sign-in in
	// progress, "<source>.<binding>", for /api/v1/auth only.
	signInBindingCookie = "gpuworks_sign_in"
	signInBindingPath   = "/api/v1/auth"
	signInBindingTTL    = 10 * time.Minute
	// signInFailurePath is the console page a refused redemption lands on,
	// with ?code=<CODE>; the sign-in page shows the code's text.
	signInFailurePath = "/login"
)

// signInRoutes mounts the sign-in routes, unauthenticated.
func (a *apiHandlers) signInRoutes(mux interface {
	Get(string, http.HandlerFunc)
}) {
	// Anyone may call them, so each is limited per client address as the
	// public routes are; a completion would otherwise let anyone keep the
	// store busy.
	mux.Get("/auth/sign-in-options", a.publicLimit("core GET /auth/sign-in-options", http.HandlerFunc(a.signInOptions)).ServeHTTP)
	mux.Get("/auth/sign-in/start", a.publicLimit("core GET /auth/sign-in/start", http.HandlerFunc(a.signInStart)).ServeHTTP)
	mux.Get("/auth/complete", a.publicLimit("core GET /auth/complete", http.HandlerFunc(a.signInComplete)).ServeHTTP)
}

// signInAvailable reports whether o's start route's feature is available
// (full or read-only); a locked or hidden feature offers no sign-in. Every
// option's start route is a public GET (checkSignIns).
func (a *apiHandlers) signInAvailable(o SignInOption) bool {
	spec := a.publicGets[o.Start]
	if spec.Feature == "" {
		return true
	}
	access := a.d.Extensions.Features.Access(spec.Feature)
	return access == featuregate.Full || access == featuregate.ReadOnly
}

// signInEntry is source's option while it is available.
func (a *apiHandlers) signInEntry(source string) (SignInOption, bool) {
	for _, o := range a.d.Extensions.SignIns {
		if o.Source == source {
			return o, a.signInAvailable(o)
		}
	}
	return SignInOption{}, false
}

// signInRefusalCodes are the codes the sign-in page shows for
// /login?code=<code>: the completion's own refusals, then the sign-in
// refusals a connector passes on (SignInRedeemer.SignInRefusals), each once.
func (a *apiHandlers) signInRefusalCodes() []string {
	out := []string{messages.ErrorIdentityTicketInvalid, messages.ErrorIdentitySourceUnavailable, messages.ErrorUserDisabled, messages.ErrorServiceUnavailable}
	if a.d.Extensions.Accounts == nil {
		return out
	}
	for _, c := range a.d.Extensions.Accounts.SignInRefusals() {
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

// Password form presentations of the sign-in options.
const (
	passwordFormShown  = "shown"
	passwordFormFolded = "folded"
)

func (a *apiHandlers) signInOptions(w http.ResponseWriter, _ *http.Request) {
	local := a.sessionPolicy.Normalized().LocalPassword
	out := dto.SignInOptions{LocalPassword: local, PasswordForm: passwordFormShown, Entries: []dto.SignInEntry{},
		RefusalCodes: a.signInRefusalCodes()}
	for _, o := range a.d.Extensions.SignIns {
		if !a.signInAvailable(o) {
			continue
		}
		out.Entries = append(out.Entries, dto.SignInEntry{Source: o.Source, Label: o.Label, Icon: o.Icon,
			URL: "/api/v1/auth/sign-in/start?source=" + url.QueryEscape(o.Source)})
	}
	// Only local administrators use a password, and everyone else has a
	// source to sign in through: the form folds behind their link.
	if local == auth.LocalPasswordLocalAdmin && len(out.Entries) > 0 {
		out.PasswordForm = passwordFormFolded
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// signInStart binds a new sign-in through source to this browser and sends it
// to the connector's start route. It never redirects anywhere but a declared
// start route of an available entry.
func (a *apiHandlers) signInStart(w http.ResponseWriter, r *http.Request) {
	source := r.URL.Query().Get("source")
	o, ok := a.signInEntry(source)
	if !ok {
		writeProductError(w, http.StatusNotFound, messages.ErrorIdentitySourceUnavailable,
			"no sign-in through this identity source is available", map[string]any{"source": source})
		return
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	binding := hex.EncodeToString(raw[:])
	http.SetCookie(w, &http.Cookie{Name: signInBindingCookie, Value: o.Source + "." + binding, Path: signInBindingPath, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: a.managementCookieSecure(r), MaxAge: int(signInBindingTTL / time.Second),
		Expires: time.Now().UTC().Add(signInBindingTTL)})
	target := url.URL{Path: "/api/v1" + o.Start, RawQuery: url.Values{"handle": {a.signInHandle(o.Source, binding)}}.Encode()}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// signInHandle is the handle of a binding for source: an HMAC under the
// binding key, so it cannot be turned back into the binding, and a handle made
// for one source is no handle of another.
func (a *apiHandlers) signInHandle(source, binding string) string {
	mac := hmac.New(sha256.New, a.d.Extensions.Accounts.BindingKey())
	mac.Write([]byte(source))
	mac.Write([]byte{0})
	mac.Write([]byte(binding))
	return hex.EncodeToString(mac.Sum(nil))
}

// signInComplete redeems a ticket in the browser that started the sign-in:
// it looks only at the binding cookie, not at Sec-Fetch-Site or Origin,
// because the return from the identity source is a cross-site top-level GET
// (ADR 0085 decision 3). The ticket must have been issued for the source the
// browser started with. It answers by redirect, to the console on success and
// to the sign-in page with ?code=<CODE> otherwise.
func (a *apiHandlers) signInComplete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// The binding is spent whatever happens next.
	http.SetCookie(w, &http.Cookie{Name: signInBindingCookie, Value: "", Path: signInBindingPath, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: a.managementCookieSecure(r), MaxAge: -1, Expires: time.Unix(0, 0)})
	fail := func(code string) {
		a.usageCounters().Inc(usagereport.KindLogin, "failed")
		http.Redirect(w, r, signInFailurePath+"?code="+url.QueryEscape(code), http.StatusFound)
	}
	// A server with no sign-in entry has no Accounts; nothing can complete.
	cookie, err := r.Cookie(signInBindingCookie)
	if err != nil || a.d.Extensions.Accounts == nil {
		fail(messages.ErrorIdentityTicketInvalid)
		return
	}
	source, binding, ok := strings.Cut(cookie.Value, ".")
	if !ok || source == "" || binding == "" {
		fail(messages.ErrorIdentityTicketInvalid)
		return
	}
	// The source's sign-in may have been withdrawn (its feature locked)
	// since the ticket was issued; asked before redeeming, so a withdrawn
	// source records no sign-in on the link and leaves the ticket to expire.
	if _, ok := a.signInEntry(source); !ok {
		fail(messages.ErrorIdentitySourceUnavailable)
		return
	}
	u, err := a.d.Extensions.Accounts.RedeemSignInTicket(r.URL.Query().Get("ticket"), source, a.signInHandle(source, binding))
	switch {
	case errors.Is(err, store.ErrSignInTicketInvalid):
		fail(messages.ErrorIdentityTicketInvalid)
		return
	case errors.Is(err, store.ErrUserDisabled):
		fail(messages.ErrorUserDisabled)
		return
	case err != nil:
		a.signInFault(fail, "redeem a sign-in ticket", source, err)
		return
	}
	policy := a.sessionPolicy.Normalized()
	credential, session, err := a.d.Store.CreateManagementSession(u, policy.IdleTimeout, policy.MaxLifetime)
	if err != nil {
		a.signInFault(fail, "create the session of a sign-in", source, err)
		return
	}
	a.setManagementCookie(w, r, credential, session.AbsoluteExpiresAt)
	a.usageCounters().Inc(usagereport.KindLogin, "ok")
	http.Redirect(w, r, "/", http.StatusFound)
}

// signInFault is a completion the server could not carry out: it is logged and
// the browser lands on the sign-in page with SERVICE_UNAVAILABLE, as a password
// sign-in answers 503 when the store fails.
func (a *apiHandlers) signInFault(fail func(string), step, source string, err error) {
	if a.d.Log != nil {
		a.d.Log.Error("sign-in through an identity source failed", "step", step, "source", source, "err", err)
	}
	fail(messages.ErrorServiceUnavailable)
}
