package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/usagereport"
)

// A refused sign-in through an identity source lands on the sign-in page
// with its refusal in a one-time cookie, never in the URL (ADR 0085 decision
// 6): a link cannot make the page claim anything, and the refusal keeps its
// params. GET /api/v1/auth/sign-in-options reads the cookie into Refusal.

const (
	signInRefusalCookie = "gpuworks_sign_in_refusal"
	// signInRefusalTTL is how long the sign-in page can show a refusal. It
	// is not cleared on read, since a page may ask for its options twice;
	// the next start and a session clear it.
	signInRefusalTTL = 60 * time.Second
	// signInRefusalMaxParam bounds each string a refusal carries, so the
	// cookie stays small whatever a connector puts in a param.
	signInRefusalMaxParam = 128
)

// signInRefusalValue is the signed content of the refusal cookie.
type signInRefusalValue struct {
	Code   string         `json:"c"`
	Params map[string]any `json:"p,omitempty"`
	// Expires is a Unix time; the cookie's own Max-Age is a browser's
	// promise, this one the server's.
	Expires int64 `json:"e"`
}

// refuseSignIn sends the browser to the sign-in page with code: a code
// outside messages.SignInRefusals is shown as SERVICE_UNAVAILABLE.
func (a *apiHandlers) refuseSignIn(w http.ResponseWriter, r *http.Request, code string, params map[string]any) {
	if !messages.IsSignInRefusal(code) {
		code, params = messages.ErrorServiceUnavailable, nil
	}
	if a.d.Extensions.Accounts != nil {
		v := signInRefusalValue{Code: code, Params: boundedParams(params), Expires: time.Now().UTC().Add(signInRefusalTTL).Unix()}
		if body, err := json.Marshal(v); err == nil {
			value := base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(a.refusalMAC(body))
			http.SetCookie(w, &http.Cookie{Name: signInRefusalCookie, Value: value, Path: signInBindingPath, HttpOnly: true,
				SameSite: http.SameSiteLaxMode, Secure: a.managementCookieSecure(r), MaxAge: int(signInRefusalTTL / time.Second),
				Expires: time.Now().UTC().Add(signInRefusalTTL)})
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, signInFailurePath, http.StatusFound)
}

// boundedParams keeps the string and number params of a refusal, each string
// at most signInRefusalMaxParam bytes.
func boundedParams(params map[string]any) map[string]any {
	if len(params) == 0 {
		return nil
	}
	out := make(map[string]any, len(params))
	for k, v := range params {
		switch x := v.(type) {
		case string:
			if len(x) > signInRefusalMaxParam {
				x = x[:signInRefusalMaxParam]
			}
			out[k] = x
		case int, int64, uint, float64:
			out[k] = x
		}
	}
	return out
}

func (a *apiHandlers) refusalMAC(body []byte) []byte {
	mac := hmac.New(sha256.New, a.d.Extensions.Accounts.RefusalKey())
	mac.Write(body)
	return mac.Sum(nil)
}

// clearSignInRefusal removes the refusal cookie, if the browser has one.
func (a *apiHandlers) clearSignInRefusal(w http.ResponseWriter, r *http.Request) {
	if _, err := r.Cookie(signInRefusalCookie); err != nil {
		return
	}
	http.SetCookie(w, &http.Cookie{Name: signInRefusalCookie, Value: "", Path: signInBindingPath, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: a.managementCookieSecure(r), MaxAge: -1, Expires: time.Unix(0, 0)})
}

// signInRefusal is the refusal the browser's cookie carries, or nil when it
// has none, it is not this server's signature, it expired, or its code is
// not a sign-in refusal.
func (a *apiHandlers) signInRefusal(r *http.Request) *dto.ProductMessage {
	c, err := r.Cookie(signInRefusalCookie)
	if err != nil || a.d.Extensions.Accounts == nil {
		return nil
	}
	encBody, encMAC, ok := cut(c.Value)
	if !ok {
		return nil
	}
	body, err1 := base64.RawURLEncoding.DecodeString(encBody)
	sum, err2 := base64.RawURLEncoding.DecodeString(encMAC)
	if err1 != nil || err2 != nil || !hmac.Equal(sum, a.refusalMAC(body)) {
		return nil
	}
	var v signInRefusalValue
	if json.Unmarshal(body, &v) != nil || !messages.IsSignInRefusal(v.Code) || time.Now().UTC().Unix() >= v.Expires {
		return nil
	}
	pe := messages.NewProductError(v.Code, signInRefusalFallback[v.Code], v.Params)
	return &dto.ProductMessage{Code: pe.Code(), Params: pe.Params(), Message: pe.Error()}
}

func cut(s string) (string, string, bool) {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '.' {
			return s[:i], s[i+1:], i > 0 && i < len(s)-1
		}
	}
	return "", "", false
}

// signInRefusalFallback is the English text of each sign-in refusal.
var signInRefusalFallback = map[string]string{
	messages.ErrorIdentityTicketInvalid:     "this sign-in could not be completed; it may have expired or been started in another browser",
	messages.ErrorIdentitySourceUnavailable: "signing in through this identity source is not available now",
	messages.ErrorUserDisabled:              "this account is disabled",
	messages.ErrorIdentityNotProvisioned:    "no account is linked to this identity, and this server creates none",
	messages.ErrorIdentityUsernameTaken:     "another account already has this username",
	messages.ErrorIdentitySignInFailed:      "the identity source did not confirm this sign-in",
	messages.ErrorServiceUnavailable:        "the server could not complete this sign-in",
}

// SignInOutcome is how a connector's sign-in ends, as FinishSignIn takes it:
// a ticket to redeem, or a refusal with its params; Err is logged.
type SignInOutcome struct {
	Ticket  string
	Refusal string
	Params  map[string]any
	Err     error
}

// SignInFinisher sends a browser on from a connector's callback: to the
// core's completion with a ticket, or to the sign-in page with a refusal.
// It is the one place a sign-in's outcome becomes the browser's next stop;
// compiled modules reach it through app.Host, and a plugin package's
// response would go through the same.
type SignInFinisher func(w http.ResponseWriter, r *http.Request, source string, out SignInOutcome)

// signInFinisher is the router's finisher; Router hands it to
// ExtensionDeps.Finish.
func signInFinisher(a *apiHandlers) SignInFinisher {
	return func(w http.ResponseWriter, r *http.Request, source string, out SignInOutcome) {
		if out.Ticket != "" && out.Refusal == "" {
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, "/api/v1/auth/complete?ticket="+url.QueryEscape(out.Ticket), http.StatusFound)
			return
		}
		code := out.Refusal
		if out.Err != nil && a.d.Log != nil && (code == messages.ErrorServiceUnavailable || !messages.IsSignInRefusal(code)) {
			a.d.Log.Error("sign-in through an identity source failed", "step", "connector sign-in", "source", source, "err", out.Err)
		}
		a.usageCounters().Inc(usagereport.KindLogin, "failed")
		a.refuseSignIn(w, r, code, out.Params)
	}
}
