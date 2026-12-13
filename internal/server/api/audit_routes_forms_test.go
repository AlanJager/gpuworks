package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// auditForm is a covered write route sent in a form that names several
// objects, changes several fields, or deletes other resources with the one
// it names, in one request. Its write still commits once: one event for
// each object the request names or deletes, each in its object's tenant,
// all in that transaction (ADR 0104 decision 2), never one per step or per
// item the write goes through.
type auditForm struct {
	route string
	// do prepares what the request needs, sends it and returns the response
	// and the objects the request names, one event each.
	do func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, []store.AuditObject)
}

var auditForms = map[string]auditForm{
	"storage settings, both fields": {route: "PATCH /api/v1/storages/settings",
		do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, []store.AuditObject) {
			return rig.request(http.MethodPatch, "/api/v1/storages/settings", `{"control_plane_name":"site-b","reserve_free_bytes":1024}`),
				[]store.AuditObject{settingObject(store.SettingControlPlane.String()), settingObject(store.SettingStoragePolicy.String())}
		}},
	"two proxies put in a new order": {route: "PUT /api/v1/pull/proxies/order",
		do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, []store.AuditObject) {
			first, second := rig.pullProxy(t), rig.pullProxy(t)
			return rig.request(http.MethodPut, "/api/v1/pull/proxies/order", fmt.Sprintf(`{"ids":[%d,%d]}`, second, first)),
				[]store.AuditObject{{Kind: store.AuditObjectPullProxy, ID: fmt.Sprint(second)}, {Kind: store.AuditObjectPullProxy, ID: fmt.Sprint(first)}}
		}},
	"two source rules put in a new order": {route: "PUT /api/v1/pull/source-rules/order",
		do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, []store.AuditObject) {
			first := rig.pullRule(t)
			second, err := rig.st.CreatePullSourceRule(testAudit, store.PullSourceRuleSpec{Match: "ghcr.io", Endpoints: []string{"m.example"}, AllowUpstream: true})
			if err != nil {
				t.Fatal(err)
			}
			return rig.request(http.MethodPut, "/api/v1/pull/source-rules/order", fmt.Sprintf(`{"ids":[%d,%d]}`, second.ID, first)),
				[]store.AuditObject{{Kind: store.AuditObjectPullRule, ID: fmt.Sprint(second.ID), Name: "ghcr.io"}, {Kind: store.AuditObjectPullRule, ID: fmt.Sprint(first), Name: "docker.io"}}
		}},
	"slurm entry deleted with its two offline nodes": {route: "DELETE /api/v1/slurm/clusters/{uuid}",
		do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, []store.AuditObject) {
			uuid, _ := enrolledSlurmNode(t, rig.tokenRig, "gpu-1", "gpu-2")
			c, err := rig.st.SlurmClusterByUUID(uuid)
			if err != nil {
				t.Fatal(err)
			}
			var nodes []store.Node
			if err := rig.st.DB().Where("slurm_cluster_id = ?", c.ID).Order("id").Find(&nodes).Error; err != nil || len(nodes) != 2 {
				t.Fatalf("enrolled nodes = %d, %v; want 2", len(nodes), err)
			}
			rec := rig.request(http.MethodDelete, "/api/v1/slurm/clusters/"+uuid+"?with_offline_nodes=true", "")
			var left int64
			rig.st.DB().Model(&store.Node{}).Where("slurm_cluster_id > 0").Count(&left)
			if left != 0 {
				t.Fatalf("%d nodes left after the deletion", left)
			}
			return rec, []store.AuditObject{slurmObject(c), nodeObject(&nodes[0]), nodeObject(&nodes[1])}
		}},
	"node deleted with another tenant's stopped deployment": {route: "DELETE /api/v1/nodes/{uuid}",
		do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, []store.AuditObject) {
			n := rig.node(t)
			dep := secondTenantDeployment(t, rig, func(d *store.Deployment) { d.NodeID, d.NodeIDs = n.ID, fmt.Sprintf("[%d]", n.ID) })
			rec := rig.request(http.MethodDelete, "/api/v1/nodes/"+n.UUID+"?force=true&delete_stopped_deployments=true", "")
			return rec, []store.AuditObject{nodeObject(n), deploymentObject(dep)}
		}},
	"model deleted with another tenant's stopped deployment": {route: "DELETE /api/v1/models/{id}",
		do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, []store.AuditObject) {
			m := rig.model(t, &store.Model{Source: "huggingface", SourceID: "acme/model", Revision: "main", Name: "model"})
			dep := secondTenantDeployment(t, rig, func(d *store.Deployment) { d.ModelID = m.ID })
			rec := rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/models/%d?delete_stopped_deployments=true", m.ID), "")
			return rec, []store.AuditObject{modelObject(m), deploymentObject(dep)}
		}},
	"network attached to two nodes": {route: "POST /api/v1/networks/{id}/attachments/batch",
		do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, []store.AuditObject) {
			acceleratorNodes(t, &networkAPI{t: t, store: rig.st})
			id := rig.network(t, `{"name":"npu","roles":["compute"],"type":"accelerator_rdma"}`)
			rec := rig.request(http.MethodPost, "/api/v1/networks/"+id+"/attachments/batch", `{"node_uuids":["npu-1","npu-2"]}`)
			var attached int64
			rig.st.DB().Model(&store.NetworkAttachment{}).Where("network_id = ? AND node_id > 0", parseUint(id)).Count(&attached)
			if attached != 2 {
				t.Fatalf("%d nodes attached, want 2", attached)
			}
			return rec, []store.AuditObject{networkObject(id, "npu")}
		}},
	"network attached to a new node beside one already attached": {route: "POST /api/v1/networks/{id}/attachments/batch",
		do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, []store.AuditObject) {
			acceleratorNodes(t, &networkAPI{t: t, store: rig.st})
			id := rig.network(t, `{"name":"npu","roles":["compute"],"type":"accelerator_rdma"}`)
			if rec := rig.request(http.MethodPost, "/api/v1/networks/"+id+"/attachments/batch", `{"node_uuids":["npu-1"]}`); rec.Code != http.StatusOK {
				t.Fatalf("attach = %d %s", rec.Code, rec.Body)
			}
			return rig.request(http.MethodPost, "/api/v1/networks/"+id+"/attachments/batch", `{"node_uuids":["npu-1","npu-2"]}`),
				[]store.AuditObject{networkObject(id, "npu")}
		}},
}

// TestWriteRoutesNamingSeveralObjectsCommitOneEventEach: a covered route
// sent in a form that names several objects or fields appends one ok event
// per object the request names, all of the same request and none from the
// queue: the steps of the write (two settings, the nodes of a Slurm entry,
// the nodes of a batch) are one transaction.
//
//	go test -tags tenantguard ./internal/server/api -run TestWriteRoutesNamingSeveralObjectsCommitOneEventEach
func TestWriteRoutesNamingSeveralObjectsCommitOneEventEach(t *testing.T) {
	routes := writeRoutesWithAction(t)
	for _, name := range auditSortedKeys(auditForms) {
		form := auditForms[name]
		t.Run(name, func(t *testing.T) {
			if _, ok := auditCases[form.route]; !ok {
				t.Fatalf("%q has no case in auditCases", form.route)
			}
			rig := newAuditRig(t)
			rec, want := form.do(t, rig)
			if rec.Code < 200 || rec.Code > 299 {
				t.Fatalf("the write did not succeed: %d %s", rec.Code, rec.Body)
			}
			rig.st.FlushAuditQueue(context.Background())
			got := rig.events()[rig.before:]
			if len(got) != len(want) {
				t.Fatalf("%d events, want %d: %+v", len(got), len(want), got)
			}
			for i, ev := range got {
				assertAuditEvent(t, rig, ev, routes[form.route], want[i])
				if deref(ev.RequestID) != deref(got[0].RequestID) {
					t.Fatalf("event %d is of request %q, the first of %q", i, deref(ev.RequestID), deref(got[0].RequestID))
				}
			}
			assertNoSentinel(t, rig.events())
		})
	}
}

// A request that changes both storage settings, one of them refused,
// changes neither: no ok event is committed, and the queue records the
// refusal with the refused field's code.
//
//	go test -tags tenantguard ./internal/server/api -run TestStorageSettingsWithARefusedFieldChangeNothing
func TestStorageSettingsWithARefusedFieldChangeNothing(t *testing.T) {
	rig := newAuditRig(t)
	before, err := rig.st.EnsureControlPlaneIdentity()
	if err != nil {
		t.Fatal(err)
	}
	rec := rig.request(http.MethodPatch, "/api/v1/storages/settings", `{"control_plane_name":"site-c","reserve_free_bytes":-1}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("refused field = %d %s", rec.Code, rec.Body)
	}
	if committed := rig.events()[rig.before:]; len(committed) != 0 {
		t.Fatalf("a refused request committed %d events: %+v", len(committed), committed)
	}
	after, err := rig.st.EnsureControlPlaneIdentity()
	if err != nil || after.Name != before.Name {
		t.Fatalf("name after the refusal = %q (%v), want %q", after.Name, err, before.Name)
	}
	rig.st.FlushAuditQueue(context.Background())
	queued := rig.events()[rig.before:]
	if len(queued) != 1 || queued[0].Result != store.AuditResultRefused || deref(queued[0].Code) != ErrorFieldInvalid {
		t.Fatalf("want one refused %s event, got %+v", ErrorFieldInvalid, queued)
	}
}

// secondTenantDeployment makes a stopped deployment "theirs" in tenant 2,
// owned by an account of that tenant; place points it at what the request
// deletes.
func secondTenantDeployment(t *testing.T, rig *auditRig, place func(*store.Deployment)) *store.Deployment {
	t.Helper()
	if err := rig.st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	carol, _, err := rig.st.InTenant(2).CreateExternalUser(testAudit, "carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	dep := &store.Deployment{TenantID: 2, OwnerAccountID: carol.ID, Name: "theirs", ServedName: "theirs", State: store.DeployStopped}
	place(dep)
	if _, err := createDeployment(rig.st, dep); err != nil {
		t.Fatal(err)
	}
	return dep
}

// deploymentObject is dep as its events name it, in its tenant.
func deploymentObject(dep *store.Deployment) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectDeployment, ID: fmt.Sprint(dep.ID), Name: dep.Name, Tenant: dep.TenantID}
}
