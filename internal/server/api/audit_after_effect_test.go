package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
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
// none until the queue flushes its refused event (no agent RPC is sent
// here, so no effect is attempted).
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

// An effect the agent fails, which the handler answers 409, is recorded
// failed with the response's code in its own transaction before the
// response returns, not queued as a refusal (ADR 0104 decision 3); a
// refusal before the effect is attempted (the node is offline) stays a
// queued refusal.
//
//	go test -tags tenantguard ./internal/server/api -run TestAnEffectThatFailsIsRecordedFailed
func TestAnEffectThatFailsIsRecordedFailed(t *testing.T) {
	online := true
	rig := newAuditRig(t, func(d *Deps) {
		d.Online = func(string) bool { return online }
		d.CallNode = func(ctx context.Context, _, _ string, _ any) (json.RawMessage, error) {
			store.NoteEffect(ctx) // the hub notes every RPC it sends
			return nil, errors.New("the agent could not replace its binary")
		}
	})
	const route = "POST /api/v1/nodes/{uuid}/upgrade"
	action := writeRoutesWithAction(t)[route]

	rec := rig.request(http.MethodPost, "/api/v1/nodes/node-a/upgrade", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("upgrade with a failing agent = %d %s", rec.Code, rec.Body)
	}
	got := rig.events()[rig.before:]
	if len(got) != 1 {
		t.Fatalf("%d events committed before the response, want the failed one: %+v", len(got), got)
	}
	ev := got[0]
	if ev.Result != store.AuditResultFailed || deref(ev.Code) != messages.ErrorConflict || ev.Action != action ||
		deref(ev.ObjectKind) != store.AuditObjectNode || deref(ev.ObjectID) != "node-a" {
		t.Fatalf("event = %s %q %s on %s %q, want failed CONFLICT %s on node node-a",
			ev.Result, deref(ev.Code), ev.Action, deref(ev.ObjectKind), deref(ev.ObjectID), action)
	}

	online = false
	rec = rig.request(http.MethodPost, "/api/v1/nodes/node-a/upgrade", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("upgrade of an offline node = %d %s", rec.Code, rec.Body)
	}
	if committed := rig.events()[rig.before:]; len(committed) != 0 {
		t.Fatalf("a refusal committed %d events before the queue flushed", len(committed))
	}
	rig.st.FlushAuditQueue(context.Background())
	queued := rig.events()[rig.before:]
	if len(queued) != 1 || queued[0].Result != store.AuditResultRefused || deref(queued[0].Code) != ErrorNodeOffline {
		t.Fatalf("offline: want one refused %s event, got %+v", ErrorNodeOffline, queued)
	}
}

// A 4xx is a refusal when the effect was not attempted. On a route whose
// effect is its own transaction (creating a storage), it stays a refusal
// even after an agent RPC that checked the request, such as the probe of a
// shared storage, whether the probe refuses or the agent fails to answer.
// On an after-effect route, a service that refuses before it sends the
// agent anything (a model sync to an offline target) leaves the flag
// unset. Both refusals go through the queue and commit nothing first.
//
//	go test -tags tenantguard ./internal/server/api -run TestARefusalBeforeTheEffectIsRecordedRefused
func TestARefusalBeforeTheEffectIsRecordedRefused(t *testing.T) {
	var probeErr error
	rig := newAuditRig(t, func(d *Deps) {
		d.Online = func(string) bool { return true }
		d.CallNode = func(ctx context.Context, _, method string, _ any) (json.RawMessage, error) {
			store.NoteEffect(ctx) // the hub notes every RPC it sends
			if method != proto.RPCStorageProbe {
				return nil, fmt.Errorf("unexpected RPC %s", method)
			}
			if probeErr != nil {
				return nil, probeErr
			}
			return json.Marshal(proto.StorageProbeResult{OK: false, Reason: "missing_client", Message: "mount helper missing"})
		}
		// The controller refuses a sync to an offline target before it
		// sends anything.
		d.ModelTransfers = &fakeTransfers{sync: func(uint, string, string, int) (*store.ModelFile, error) {
			return nil, errors.New("target node is offline")
		}}
	})
	if _, err := rig.st.RegisterNode("gpu-probe", store.HashToken("t"), "gpu-probe"); err != nil {
		t.Fatal(err)
	}
	refused := func(name, method, path, body, code string) {
		t.Helper()
		rec := rig.request(method, path, body)
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s = %d %s", name, rec.Code, rec.Body)
		}
		if committed := rig.events()[rig.before:]; len(committed) != 0 {
			t.Fatalf("%s: a refusal committed %d events before the queue flushed: %+v", name, len(committed), committed)
		}
		rig.st.FlushAuditQueue(context.Background())
		queued := rig.events()[rig.before:]
		if len(queued) != 1 || queued[0].Result != store.AuditResultRefused || deref(queued[0].Code) != code {
			t.Fatalf("%s: want one refused %s event, got %+v", name, code, queued)
		}
	}
	const storage = `{"name":"model-archive","type":"nfs","export":"nfs.example.internal:/export/models"}`
	refused("the probe refuses the storage", http.MethodPost, "/api/v1/storages", storage, ErrorStorageProbeFailed)
	probeErr = errors.New("agent gone")
	refused("the agent fails to probe", http.MethodPost, "/api/v1/storages", storage, ErrorStorageProbeFailed)

	refused("a sync to an offline target", http.MethodPost, "/api/v1/models/7/nodes/gpu-probe/sync", `{"source_node":"gpu-src"}`, messages.ErrorConflict)
}

// On the upload route the effect is the stream to the agent. An agent that
// fails the upload after the stream ran (an archive it could not extract)
// is a failed effect, appended before the response, not a refusal. A
// client that goes before any answer leaves a failed REQUEST_ABANDONED
// event, never an ok one.
//
//	go test -tags tenantguard ./internal/server/api -run TestAnUploadThatFailsOrIsAbandonedIsRecordedFailed
func TestAnUploadThatFailsOrIsAbandonedIsRecordedFailed(t *testing.T) {
	rig := newStorageFilesRig(t)
	events := func() []store.AuditEvent {
		var rows []store.AuditEvent
		if err := rig.st.DB().Order("id").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		return rows
	}
	rig.streams.upload = func(_ context.Context, _ string, _ proto.StreamHeader, body io.Reader) (proto.StorageFilesStatus, error) {
		n, _ := io.Copy(io.Discard, body)
		return proto.StorageFilesStatus{State: proto.StorageFilesFailed, Code: proto.StorageFilesErrExtractFailed, Error: "not a tar archive", Bytes: n}, nil
	}
	before := len(events())
	rec := rig.do(rig.admin, http.MethodPut, rig.url(rig.shared, "/upload?path=files/data&extract=tar"), strings.NewReader("not a tar"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("upload of a bad archive = %d %s", rec.Code, rec.Body)
	}
	got := events()[before:]
	if len(got) != 1 || got[0].Result != store.AuditResultFailed || deref(got[0].Code) != ErrorStorageFileExtractFailed {
		t.Fatalf("want one failed %s event before the response, got %+v", ErrorStorageFileExtractFailed, got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	rig.streams.upload = func(ctx context.Context, _ string, _ proto.StreamHeader, _ io.Reader) (proto.StorageFilesStatus, error) {
		cancel() // the client closes the connection mid-body
		return proto.StorageFilesStatus{}, ctx.Err()
	}
	before = len(events())
	req := httptest.NewRequest(http.MethodPut, rig.url(rig.shared, "/upload?path=files/b.txt"), strings.NewReader("partial")).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+rig.admin)
	rec = httptest.NewRecorder()
	rig.h.ServeHTTP(rec, req)
	rig.st.FlushAuditQueue(context.Background())
	got = events()[before:]
	if len(got) != 1 || got[0].Result != store.AuditResultFailed || deref(got[0].Code) != messages.ErrorRequestAbandoned {
		t.Fatalf("want one failed %s event for the abandoned upload, got %+v", messages.ErrorRequestAbandoned, got)
	}
}
