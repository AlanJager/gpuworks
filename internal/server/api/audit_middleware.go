package api

import (
	"bufio"
	"context"
	"net"
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The audit middleware (ADR 0104 decision 3) runs inside managementAuth,
// right after the identity is known and before the platform token rules and
// the action check, so their refusals are recorded too. It handles the write
// routes with an action, auditNoEffect excepted. After the handler: a 4xx is
// recorded as refused and a 5xx as failed, with the product code the
// response carried (the handlers hand it to the writer through
// noteProductError, as to the access log) or the status's generic code; a
// request whose client went before any answer is recorded as failed
// (REQUEST_ABANDONED), not as the 200 nothing written would mean; a
// 2xx whose request committed no event of its own (an extension route that
// appended none, or a core route that forgot, which the contract test
// catches) gets a route-level ok event, unless its write found nothing to
// change (store.AuditMark.Unchanged: a repeated cancel, a batch whose every
// item was refused), which on a core route records nothing. All of them go
// through the store's bounded queue (Store.QueueAudit): no I/O on the
// request path. The routes on auditAfterEffect are the exception: their ok
// or failed event is appended in its own transaction before the request ends
// (appendAfterEffect), since their effect has no transaction of ours to
// share and an ok outcome must not be dropped by a full queue. On every
// route a 4xx after the effect was attempted is failed, not refused
// (audit_effect.go): on an auditAfterEffect route the hub notes each RPC or
// stream it sends for the request, and a core route whose handler acts
// outside the database before its write (the SSH uninstall of a node
// deletion) notes it itself, while the checks it sends an agent first are
// on store.EffectPrecondition. A request that committed an event of its
// own (a write, or an effect's ok or failed event) gets nothing more.

// auditActionKey carries the action of a compiled extension's route, which
// the core's table does not know, with the extension's name.
type auditActionKey struct{}

type auditRouteAction struct{ action, extension string }

// withAuditAction is h with the action of extension's route put where the
// audit middleware reads it.
func withAuditAction(action, extension string, h http.Handler) http.Handler {
	v := auditRouteAction{action: action, extension: extension}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auditActionKey{}, v)))
	})
}

// auditedAction is the action the audit middleware records r under, and
// whether r is audited at all: a write (not GET, HEAD or OPTIONS) of a core
// route with an action that is not on auditNoEffect, of a compiled
// extension's route, or of a plugin route.
func auditedAction(r *http.Request) (string, bool) {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return "", false
	}
	if v, ok := r.Context().Value(auditActionKey{}).(auditRouteAction); ok {
		return v.action, v.action != ""
	}
	if m := matchedFrom(r); m != nil && m.route != nil {
		return m.route.Action, m.route.Action != ""
	}
	rctx := chi.RouteContext(r.Context())
	if rctx == nil {
		return "", false
	}
	pattern := rctx.RoutePattern()
	if _, skip := auditNoEffect[r.Method+" "+pattern]; skip {
		return "", false
	}
	act, ok := coreRouteAction(r.Method, pattern)
	if !ok {
		return "", false
	}
	return act.Name(), true
}

// coreAuditedRoute reports whether r is served by a core route, not by a
// compiled extension's route or a plugin's (auditedAction).
func coreAuditedRoute(r *http.Request) bool {
	if _, ok := r.Context().Value(auditActionKey{}).(auditRouteAction); ok {
		return false
	}
	m := matchedFrom(r)
	return m == nil || m.route == nil
}

// auditRequest serves next and records r's outcome when r is an audited
// write (auditedAction). r already carries its identity and mark.
func (a *apiHandlers) auditRequest(w http.ResponseWriter, r *http.Request, next http.Handler) {
	action, ok := auditedAction(r)
	if !ok || a.d.Store == nil {
		next.ServeHTTP(w, r)
		return
	}
	aw := &auditWriter{ResponseWriter: w}
	// The request's mark, and its audit for the compiled extension that
	// serves it (RequestAudit, Host.Audit).
	r, _ = withAuditMark(r)
	audit := a.auditAs(r, action)
	r = r.WithContext(context.WithValue(r.Context(), requestAuditKey{}, audit))
	r, effect := withAuditEffect(r)
	obj := store.AuditObject{ID: routeObjectID(r)}
	// A handler that panics answers 500 through the recoverer above; it is
	// recorded as failed before the panic goes on.
	defer func() {
		if p := recover(); p != nil {
			if audit.Mark.Committed() == 0 {
				a.d.Store.QueueAudit(audit, obj, store.AuditResultFailed, messages.GenericErrorCode(http.StatusInternalServerError))
			}
			panic(p)
		}
	}()
	next.ServeHTTP(aw, r)
	if audit.Mark.Committed() > 0 {
		return
	}
	eff, afterEffect := afterEffectOf(r)
	status := aw.statusCode()
	var result, code string
	switch {
	case !aw.answered() && r.Context().Err() != nil:
		// The client went before any answer: what the handler did is not
		// known to have completed, so it is not ok.
		result, code = store.AuditResultFailed, messages.ErrorRequestAbandoned
	case status >= 500:
		result, code = store.AuditResultFailed, aw.codeOr(status)
	case status >= 400 && effect.Attempted():
		// A 4xx after the effect was attempted is an effect that failed,
		// not a refusal (audit_effect.go), on a core route as on an
		// auditAfterEffect one.
		result, code = store.AuditResultFailed, aw.codeOr(status)
	case status >= 400:
		result, code = store.AuditResultRefused, aw.codeOr(status)
	case !afterEffect && audit.Mark.Unchanged() && coreAuditedRoute(r):
		// The write found nothing to change: there is no write to record.
		// Only a core route's write paths may say so; an extension's or a
		// plugin's 2xx records at least its route-level event (ADR 0104
		// decision 5).
		return
	case afterEffect || (status >= 200 && status < 300):
		result = store.AuditResultOK
	default:
		return
	}
	if afterEffect && result != store.AuditResultRefused {
		obj.Kind = eff.kind
		a.appendAfterEffect(r, audit, obj, result, code)
		return
	}
	a.d.Store.QueueAudit(audit, obj, result, code)
}

// afterEffectOf is r's entry on auditAfterEffect, if it has one.
func afterEffectOf(r *http.Request) (auditEffect, bool) {
	rctx := chi.RouteContext(r.Context())
	if rctx == nil {
		return auditEffect{}, false
	}
	eff, ok := auditAfterEffect[r.Method+" "+rctx.RoutePattern()]
	return eff, ok
}

// appendAfterEffect records the ok or failed outcome of an auditAfterEffect
// route once its effect returned, in a transaction of its own and before
// the request ends (ADR 0104 decision 3), on a context the client's going
// cannot cancel. When that append fails the event goes through the queue
// rather than nowhere.
func (a *apiHandlers) appendAfterEffect(r *http.Request, audit store.Audit, obj store.AuditObject, result, code string) {
	ctx, cancel := auditAppendContext(r)
	defer cancel()
	if err := a.d.Store.AppendAudit(ctx, audit, obj, result, code); err != nil {
		if a.d.Log != nil {
			a.d.Log.Warn("audit event of an effect not appended; queued", "err", err)
		}
		a.d.Store.QueueAudit(audit, obj, result, code)
	}
}

// routeObjectID is the id the request names in its path, as given: the last
// URL parameter of the route (an {id}, a {uuid}, a {prefix}), never
// resolved; "" for a route without one. The wildcard of a mounted route is
// not an id.
func routeObjectID(r *http.Request) string {
	rctx := chi.RouteContext(r.Context())
	if rctx == nil {
		return ""
	}
	for i := len(rctx.URLParams.Keys) - 1; i >= 0; i-- {
		if rctx.URLParams.Keys[i] != "*" {
			return rctx.URLParams.Values[i]
		}
	}
	return ""
}

// auditWriter keeps a response's status and the product code its handler
// noted, and hands the code and its parameters on to the writer it wraps
// (the access log's): noteProductError stops at the first writer that
// takes them.
type auditWriter struct {
	http.ResponseWriter
	status   int
	code     string
	hijacked bool
}

func (w *auditWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *auditWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// NoteProductError keeps the code, not the parameters: an event stores no
// parameters (ADR 0104 decision 1).
func (w *auditWriter) NoteProductError(code string, params map[string]any) {
	w.code = code
	noteProductError(w.ResponseWriter, code, params)
}

func (w *auditWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *auditWriter) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *auditWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.hijacked = true
	}
	return conn, rw, err
}

// answered reports whether the handler wrote a status, a body or a flush,
// or took the connection.
func (w *auditWriter) answered() bool { return w.status != 0 || w.hijacked }

// statusCode is the status written, 200 when the handler wrote nothing.
func (w *auditWriter) statusCode() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

// codeOr is the product code the response carried, or status's generic code
// (INTERNAL_ERROR for a 500).
func (w *auditWriter) codeOr(status int) string {
	if w.code != "" {
		return w.code
	}
	return messages.GenericErrorCode(status)
}

// requestAuditKey carries the store.Audit of an audited write request.
type requestAuditKey struct{}

// RequestAudit is the audit of the write request ctx belongs to (ADR 0104
// decision 5): who sent it, from where, with which credential, in which
// tenant, under the route's action and the request's mark. A compiled
// extension's Host builds its events from it; false outside an audited
// write request.
func RequestAudit(ctx context.Context) (store.Audit, bool) {
	a, ok := ctx.Value(requestAuditKey{}).(store.Audit)
	return a, ok
}
