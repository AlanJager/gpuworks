package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A write that answers 2xx but finds nothing to change records no event,
// neither of its own nor a route-level one: a batch delete whose every id is
// unknown, a cancel of a benchmark run that already ended, storage settings
// that name no setting, a quick registration of a model that is there, an
// attachment of only unknown nodes, adding a rail the node already uses,
// enabling an enabled account, unlocking one with no lock, revoking the keys
// of one that has none, a second disable, a second revoke of an API key and
// of a cluster entry's token, the same lock again, naming the default
// priority class or the management roles a node has, a repeated start of an
// agent upgrade batch, and a second cancel of a model download. The first of
// each repeated write, which changed something, has its event.
//
//	go test -tags tenantguard ./internal/server/api -run TestAWriteThatChangesNothingRecordsNoEvent
func TestAWriteThatChangesNothingRecordsNoEvent(t *testing.T) {
	rig := newAuditRig(t)
	unchanged := func(name string, rec func() int) {
		t.Helper()
		before := len(rig.flushed())
		if code := rec(); code/100 != 2 {
			t.Fatalf("%s = %d, want 2xx", name, code)
		}
		if got := rig.flushed()[before:]; len(got) != 0 {
			t.Fatalf("%s recorded %d events, want none: %+v", name, len(got), got)
		}
	}
	unchanged("batch delete of an unknown id", func() int {
		return rig.request(http.MethodPost, "/api/v1/models/batch-delete", `{"ids":[987654]}`).Code
	})
	run := rig.benchmark(t, "done")
	unchanged("cancel of an ended run", func() int {
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/benchmarks/%d/cancel", run.ID), "").Code
	})
	unchanged("storage settings with no setting", func() int {
		return rig.request(http.MethodPatch, "/api/v1/storages/settings", `{}`).Code
	})
	rig.model(t, &store.Model{Source: "huggingface", SourceID: "Acme/Quick", Name: "quick"})
	unchanged("quick registration of a model that is there", func() int {
		return rig.request(http.MethodPost, "/api/v1/models/quick-register", `{"source":"huggingface","source_id":"Acme/Quick","name":"quick"}`).Code
	})
	carol := rig.member("carol")
	for _, path := range []string{"enable", "unlock", "revoke-api-keys"} {
		unchanged(path+" of an account that needs none", func() int {
			return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/%s", carol.ID, path), "").Code
		})
	}
	once := func(name string, rec func() int) {
		t.Helper()
		before := len(rig.flushed())
		if code := rec(); code/100 != 2 {
			t.Fatalf("first %s = %d", name, code)
		}
		if got := rig.flushed()[before:]; len(got) != 1 || got[0].ObjectKind == nil {
			t.Fatalf("first %s recorded %+v, want one event on its object", name, got)
		}
		unchanged("second "+name, rec)
	}
	once("disable", func() int {
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/disable", carol.ID), "").Code
	})
	prefix := rig.apiKey(t, "client")
	once("revoke of an API key", func() int {
		return rig.request(http.MethodDelete, "/api/v1/apikeys/"+prefix, "").Code
	})
	slurm := rig.slurmCluster(t)
	once("revoke of a Slurm entry", func() int {
		return rig.request(http.MethodPost, "/api/v1/slurm/clusters/"+slurm.UUID+"/revoke", "").Code
	})
	kube := rig.kubeCluster(t, `{"name":"k1","server_url":"https://gw.example"}`)
	once("revoke of a Kubernetes entry", func() int {
		return rig.request(http.MethodPost, "/api/v1/kube/clusters/"+kube.UUID+"/revoke", "").Code
	})
	dave := rig.member("dave")
	once("lock with the same reason and end", func() int {
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/lock", dave.ID), `{"reason":"security"}`).Code
	})
	rig.priorityClass(t, "gold")
	once("default of a priority class", func() int {
		return rig.request(http.MethodPut, "/api/v1/priority-classes/gold/default", "").Code
	})
	roles := rig.node(t)
	once("management roles of a node", func() int {
		return rig.request(http.MethodPut, "/api/v1/nodes/"+roles.UUID+"/management-roles", `{"roles_off":["compute"]}`).Code
	})

	// The agent upgrade service answers a repeated start (the same
	// idempotency key and request) before it reaches the Store.
	up := newAuditRig(t, func(d *Deps) { withAgentUpgrades(t, d) })
	start := up.agentUpgradeRequest(t)
	n := len(up.flushed())
	if rec := up.request(http.MethodPost, "/api/v1/agent-upgrades", start); rec.Code/100 != 2 {
		t.Fatalf("first start = %d %s", rec.Code, rec.Body)
	}
	if got := up.flushed()[n:]; len(got) != 1 || got[0].ObjectKind == nil {
		t.Fatalf("first start recorded %+v, want one event on its batch", got)
	}
	n = len(up.flushed())
	if rec := up.request(http.MethodPost, "/api/v1/agent-upgrades", start); rec.Code/100 != 2 {
		t.Fatalf("repeated start = %d %s", rec.Code, rec.Body)
	}
	if got := up.flushed()[n:]; len(got) != 0 {
		t.Fatalf("repeated start recorded %+v, want none", got)
	}

	acceleratorNodes(t, &networkAPI{t: t, store: rig.st})
	npu := rig.network(t, `{"name":"npu","roles":["compute"],"type":"accelerator_rdma"}`)
	unchanged("attachment of only unknown nodes", func() int {
		return rig.request(http.MethodPost, "/api/v1/networks/"+npu+"/attachments/batch", `{"node_uuids":["nobody"]}`).Code
	})
	if rec := rig.request(http.MethodPost, "/api/v1/networks/"+npu+"/attachments/batch", `{"node_uuids":["npu-2"]}`); rec.Code != http.StatusOK {
		t.Fatalf("attach = %d %s", rec.Code, rec.Body)
	}
	unchanged("adding a rail the node uses", func() int {
		return rig.request(http.MethodPost, "/api/v1/networks/"+npu+"/hcas", `{"op":"add","node_uuid":"npu-2","hca":"npu3"}`).Code
	})

	node, err := rig.st.RegisterNode("node-dl", store.HashToken("t"), "dl")
	if err != nil {
		t.Fatal(err)
	}
	m := rig.model(t, &store.Model{Source: "huggingface", SourceID: "acme/dl", Revision: "main", Name: "dl"})
	storageID := rig.st.DefaultLocalStorageID()
	if _, err := rig.st.PrepareModelDownload(store.FileRef{ModelID: m.ID, StorageID: storageID, NodeID: node.ID}, "acme/dl"); err != nil {
		t.Fatal(err)
	}
	cancel := func() int {
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/models/%d/download/cancel", m.ID), fmt.Sprintf(`{"storage_id":%d,"node_uuid":%q}`, storageID, node.UUID)).Code
	}
	before := len(rig.flushed())
	if code := cancel(); code != http.StatusOK {
		t.Fatalf("first cancel = %d", code)
	}
	if got := rig.flushed()[before:]; len(got) != 1 || deref(got[0].ObjectKind) != store.AuditObjectModel || deref(got[0].ObjectID) != fmt.Sprint(m.ID) {
		t.Fatalf("first cancel recorded %+v, want one event on the model", got)
	}
	unchanged("second cancel of the download", cancel)
}

// An extension's or a plugin's write that answers 2xx records at least its
// route-level event even when its handler says it changed nothing (ADR 0104
// decision 5): only a core route's write paths may leave a write out.
//
//	go test -tags tenantguard ./internal/server/api -run TestAnExtensionWriteThatChangesNothingStillRecordsItsEvent
func TestAnExtensionWriteThatChangesNothingStillRecordsItsEvent(t *testing.T) {
	rig := newAuditRig(t)
	a := &apiHandlers{d: rig.deps}
	unchanged := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		audit, ok := RequestAudit(r.Context())
		if !ok {
			t.Fatal("no request audit")
		}
		audit.NoteUnchanged()
		w.WriteHeader(http.StatusOK)
	})
	serve := func(name, action string, route func(*http.Request) *http.Request) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/x/acme/things", nil)
		req = withIdentity(route(req), identity{claims: auth.Claims{UserID: rig.adminID, Username: "admin", Role: "admin", TenantID: 1}})
		before := len(rig.flushed())
		a.auditRequest(httptest.NewRecorder(), req, unchanged)
		got := rig.flushed()[before:]
		if len(got) != 1 || got[0].Action != action || got[0].Result != store.AuditResultOK {
			t.Fatalf("%s: events %+v, want the route-level ok event", name, got)
		}
	}
	serve("compiled extension", "acme.things.manage", func(r *http.Request) *http.Request {
		return r.WithContext(context.WithValue(r.Context(), auditActionKey{}, auditRouteAction{action: "acme.things.manage", extension: "acme"}))
	})
	serve("plugin", "acme.things.write", func(r *http.Request) *http.Request {
		route := &DynamicRoute{Plugin: "acme", Method: http.MethodPost, Pattern: "/things", Action: "acme.things.write"}
		return r.WithContext(context.WithValue(r.Context(), dynamicRouteKey{}, &matchedRoute{route: route, rest: "/acme/things"}))
	})
}
