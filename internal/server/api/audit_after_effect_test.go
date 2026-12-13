package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// The routes whose effect is not in the core database (auditAfterEffect,
// ADR 0104 decision 3) append their ok or failed event in a transaction of
// their own once the handler returned, before the request ends.

// auditRouteParam is a path parameter of a route pattern.
var auditRouteParam = regexp.MustCompile(`\{([^}]+)\}`)

// TestAuditAfterEffectEntriesSayWhereTheEffectIs: each entry says where its
// effect is, and names an object kind exactly when its path names an object
// (the last parameter's value is the event's object id).
//
//	go test -tags tenantguard ./internal/server/api -run TestAuditAfterEffectEntriesSayWhereTheEffectIs
func TestAuditAfterEffectEntriesSayWhereTheEffectIs(t *testing.T) {
	for route, eff := range auditAfterEffect {
		if strings.TrimSpace(eff.effect) == "" {
			t.Errorf("auditAfterEffect %q does not say where its effect is", route)
		}
		hasParam := auditRouteParam.MatchString(route)
		if hasParam != (eff.kind != "") {
			t.Errorf("auditAfterEffect %q: object kind %q, path names an object: %v", route, eff.kind, hasParam)
		}
		if _, noEffect := auditNoEffect[route]; noEffect {
			t.Errorf("%q is on both auditAfterEffect and auditNoEffect", route)
		}
	}
}

// concretePath is pattern with each parameter given a value of its own.
func concretePath(pattern string) string {
	return auditRouteParam.ReplaceAllStringFunc(pattern, func(p string) string {
		return "p-" + strings.Trim(p, "{}")
	})
}

// lastParamValue is the value concretePath gives the last parameter of
// pattern, "" when it has none.
func lastParamValue(pattern string) string {
	all := auditRouteParam.FindAllString(pattern, -1)
	if len(all) == 0 {
		return ""
	}
	return "p-" + strings.Trim(all[len(all)-1], "{}")
}

// TestEveryAfterEffectRouteAppendsItsEvent sends each auditAfterEffect
// route an administrator's request on a router without the services the
// routes use, so most answer 503 and some 2xx or 4xx: a 2xx or 5xx has its
// ok or failed event committed before the response returns, without the
// queue, under the route's action and naming the path's object; a 4xx has
// none until the queue flushes its refused event.
//
//	go test -tags tenantguard ./internal/server/api -run TestEveryAfterEffectRouteAppendsItsEvent
func TestEveryAfterEffectRouteAppendsItsEvent(t *testing.T) {
	routes := writeRoutesWithAction(t)
	rig := newAuditRig(t)
	// One actor's queued refusals are limited (a burst of 20): a fresh rig,
	// with a fresh administrator, before the limiter would drop one.
	refusals := 0
	for _, route := range auditSortedKeys(auditAfterEffect) {
		if refusals == 15 {
			assertNoSentinel(t, rig.events())
			rig, refusals = newAuditRig(t), 0
		}
		eff := auditAfterEffect[route]
		method, pattern, _ := strings.Cut(route, " ")
		rec := rig.request(method, concretePath(pattern), `{}`)
		committed := rig.events()[rig.before:]
		wantID := lastParamValue(pattern)
		var ev store.AuditEvent
		switch {
		case rec.Code >= 400 && rec.Code < 500:
			refusals++
			if len(committed) != 0 {
				t.Errorf("%s answered %d and committed %d events before the queue flushed", route, rec.Code, len(committed))
				continue
			}
			rig.st.FlushAuditQueue(context.Background())
			queued := rig.events()[rig.before:]
			if len(queued) != 1 || queued[0].Result != store.AuditResultRefused {
				t.Errorf("%s answered %d: want one refused event from the queue, got %+v", route, rec.Code, queued)
				continue
			}
			// A refusal names what the path gives, without a kind.
			if got := deref(queued[0].ObjectID); got != wantID {
				t.Errorf("%s: refused event object id %q, want %q", route, got, wantID)
			}
			continue
		default:
			if len(committed) != 1 {
				t.Errorf("%s answered %d and committed %d events before it returned, want 1: %+v", route, rec.Code, len(committed), committed)
				continue
			}
			ev = committed[0]
		}
		wantResult := store.AuditResultOK
		if rec.Code >= 500 {
			wantResult = store.AuditResultFailed
		}
		if ev.Result != wantResult || ev.Action != routes[route] || deref(ev.ObjectKind) != eff.kind || deref(ev.ObjectID) != wantID {
			t.Errorf("%s answered %d: event %s %s on %s %q, want %s %s on %s %q", route, rec.Code,
				ev.Result, ev.Action, deref(ev.ObjectKind), deref(ev.ObjectID), wantResult, routes[route], eff.kind, wantID)
		}
		if wantResult == store.AuditResultFailed && deref(ev.Code) == "" {
			t.Errorf("%s: failed event without a code", route)
		}
		if ev.ActorKind != store.AuditActorSession || deref(ev.CredentialRef) != rig.sessionRef() {
			t.Errorf("%s: actor %s with %q, want the administrator's session", route, ev.ActorKind, deref(ev.CredentialRef))
		}
	}
	assertNoSentinel(t, rig.events())
}

// TestAfterEffectOutcomeIsTheEffects: an effect that succeeds is recorded
// ok, one that fails is recorded failed with the response's code, each once,
// naming the plugin the path gives.
//
//	go test -tags tenantguard ./internal/server/api -run TestAfterEffectOutcomeIsTheEffects
func TestAfterEffectOutcomeIsTheEffects(t *testing.T) {
	plugins := &fakePlugins{}
	rig := newAuditRig(t, func(d *Deps) { d.Extensions.Plugins = plugins })
	routes := writeRoutesWithAction(t)
	const route = "POST /api/v1/plugins/{id}/restart"

	rec := rig.request(http.MethodPost, "/api/v1/plugins/acme_backup/restart", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("restart: %d %s", rec.Code, rec.Body)
	}
	got := rig.events()[rig.before:]
	if len(got) != 1 {
		t.Fatalf("%d events, want 1: %+v", len(got), got)
	}
	assertAuditEvent(t, rig, got[0], routes[route], store.AuditObject{Kind: store.AuditObjectPlugin, ID: "acme_backup"})

	plugins.err = errors.New("the process did not start")
	rec = rig.request(http.MethodPost, "/api/v1/plugins/acme_backup/restart", "")
	if rec.Code < 500 {
		t.Fatalf("failing restart: %d %s", rec.Code, rec.Body)
	}
	got = rig.events()[rig.before:]
	if len(got) != 1 || got[0].Result != store.AuditResultFailed || deref(got[0].Code) == "" {
		t.Fatalf("failing restart: want one failed event with a code, got %+v", got)
	}
}

// With the agent upgrade service, upgrading one node queues it in a batch:
// that write records its own event in its transaction, naming the batch,
// and the middleware adds nothing.
//
//	go test -tags tenantguard ./internal/server/api -run TestUpgradingANodeRecordsItsBatch
func TestUpgradingANodeRecordsItsBatch(t *testing.T) {
	rig := newAuditRig(t, func(d *Deps) { withAgentUpgrades(t, d) })
	rec := rig.request(http.MethodPost, "/api/v1/nodes/upgrade-a/upgrade", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upgrade = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		RunID uint `json:"run_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	rig.st.FlushAuditQueue(context.Background())
	got := rig.events()[rig.before:]
	if len(got) != 1 || deref(got[0].ObjectKind) != store.AuditObjectAgentUpgrade || deref(got[0].ObjectID) != fmt.Sprint(out.RunID) {
		t.Fatalf("events = %+v, want the batch's one", got)
	}
}
