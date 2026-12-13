package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The audit cases of the fleet: nodes and their access, cards and runtime,
// cluster entries, networks and agent upgrade batches.
var auditCasesFleet = map[string]auditCase{
	// Nodes: platform data, named by UUID and display name.
	"PATCH /api/v1/nodes/{uuid}/name": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.node(t)
		return rig.request(http.MethodPatch, "/api/v1/nodes/"+n.UUID+"/name", `{"name":"gpu-a"}`), store.AuditObject{Kind: store.AuditObjectNode, ID: n.UUID, Name: "gpu-a"}
	}},
	// A deletion forced past the agent's uninstall: the event is the
	// node's, in the transaction that deletes it.
	"DELETE /api/v1/nodes/{uuid}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.node(t)
		return rig.request(http.MethodDelete, "/api/v1/nodes/"+n.UUID+"?force=true", ""), nodeObject(n)
	}},
	"PUT /api/v1/nodes/{uuid}/labels": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.node(t)
		return rig.request(http.MethodPut, "/api/v1/nodes/"+n.UUID+"/labels", `{"labels":{"zone":"a"}}`), nodeObject(n)
	}},
	"PUT /api/v1/nodes/{uuid}/scheduling": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.node(t)
		return rig.request(http.MethodPut, "/api/v1/nodes/"+n.UUID+"/scheduling", `{"scheduling":"cordoned"}`), nodeObject(n)
	}},
	"POST /api/v1/nodes/{uuid}/token/regenerate": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.node(t)
		return rig.request(http.MethodPost, "/api/v1/nodes/"+n.UUID+"/token/regenerate", ""), nodeObject(n)
	}},
	// Node access: the event names the node, never the credential.
	"PUT /api/v1/nodes/{uuid}/ssh": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.node(t)
		return rig.request(http.MethodPut, "/api/v1/nodes/"+n.UUID+"/ssh", `{"host":"gpu.example","port":22,"user":"ubuntu","password":"`+auditSentinel+`"}`), nodeObject(n)
	}},
	"DELETE /api/v1/nodes/{uuid}/ssh": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.node(t)
		if _, err := rig.st.SetNodeSSHCredential(n.UUID, "gpu.example", 22, "ubuntu", store.NodeSSHSecrets{Password: "x"}); err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodDelete, "/api/v1/nodes/"+n.UUID+"/ssh", ""), nodeObject(n)
	}},
	"PUT /api/v1/nodes/{uuid}/server-dial-address": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n, _, err := rig.st.CreateNodePending("dialed", "server_dial")
		if err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodPut, "/api/v1/nodes/"+n.UUID+"/server-dial-address", `{"host_address":"10.0.0.9"}`), nodeObject(n)
	}},
	"PUT /api/v1/nodes/{uuid}/server-url": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n, _, err := rig.st.CreateNodePending("dialing", "agent_dial")
		if err != nil {
			t.Fatal(err)
		}
		if err := rig.st.SetNodeServerURL(n.UUID, "http://old.example:8800"); err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodPut, "/api/v1/nodes/"+n.UUID+"/server-url", `{"server_url":"http://new.example:8800"}`), nodeObject(n)
	}},
	"PUT /api/v1/ssh-key": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		key, err := provision.GeneratePlatformKey("audit-test")
		if err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodPut, "/api/v1/ssh-key", `{"private_key_pem":`+strconv.Quote(key.PrivatePEM)+`}`),
			store.AuditObject{Kind: store.AuditObjectSSHKey, ID: key.Fingerprint, Name: key.Fingerprint}
	}},
	"POST /api/v1/ssh-key/rotate": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/ssh-key/rotate", "")
		var out struct {
			Fingerprint string `json:"fingerprint"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, store.AuditObject{Kind: store.AuditObjectSSHKey, ID: out.Fingerprint, Name: out.Fingerprint}
	}},
	// Cluster entries: platform data, named by UUID and name; never the
	// enrollment token.
	"POST /api/v1/kube/clusters": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/kube/clusters", `{"name":"k1","server_url":"https://gw.example"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectKubeCluster, ID: createdField(rec, "uuid"), Name: "k1"}
	}},
	"PUT /api/v1/kube/clusters/{uuid}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.kubeCluster(t, `{"name":"k1","server_url":"https://gw.example"}`)
		return rig.request(http.MethodPut, "/api/v1/kube/clusters/"+c.UUID, `{"name":"k2"}`), store.AuditObject{Kind: store.AuditObjectKubeCluster, ID: c.UUID, Name: "k2"}
	}},
	"PUT /api/v1/kube/clusters/{uuid}/pools": {deps: withKubeSource, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		providers, err := rig.st.ListProviders()
		if err != nil || len(providers) != 1 {
			t.Fatalf("providers: %v %v", providers, err)
		}
		c := rig.kubeCluster(t, fmt.Sprintf(`{"name":"k1","server_url":"https://gw.example","provider_id":%d,"provider_cluster_id":"c-gpu","provider_pool_ids":["np-1"]}`, providers[0].ID))
		return rig.request(http.MethodPut, "/api/v1/kube/clusters/"+c.UUID+"/pools", `{"provider_pool_ids":["np-ppu"]}`), kubeObject(c)
	}},
	"POST /api/v1/kube/clusters/{uuid}/revoke": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.kubeCluster(t, `{"name":"k1","server_url":"https://gw.example"}`)
		return rig.request(http.MethodPost, "/api/v1/kube/clusters/"+c.UUID+"/revoke", ""), kubeObject(c)
	}},
	"DELETE /api/v1/kube/clusters/{uuid}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.kubeCluster(t, `{"name":"k1","server_url":"https://gw.example"}`)
		return rig.request(http.MethodDelete, "/api/v1/kube/clusters/"+c.UUID, ""), kubeObject(c)
	}},
	"POST /api/v1/slurm/clusters": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/slurm/clusters", `{"name":"s1","server_url":"https://gw.example:8800"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectSlurmCluster, ID: createdField(rec, "uuid"), Name: "s1"}
	}},
	"PUT /api/v1/slurm/clusters/{uuid}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.slurmCluster(t)
		return rig.request(http.MethodPut, "/api/v1/slurm/clusters/"+c.UUID, `{"name":"s2"}`), store.AuditObject{Kind: store.AuditObjectSlurmCluster, ID: c.UUID, Name: "s2"}
	}},
	"POST /api/v1/slurm/clusters/{uuid}/revoke": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.slurmCluster(t)
		return rig.request(http.MethodPost, "/api/v1/slurm/clusters/"+c.UUID+"/revoke", ""), slurmObject(c)
	}},
	"DELETE /api/v1/slurm/clusters/{uuid}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.slurmCluster(t)
		return rig.request(http.MethodDelete, "/api/v1/slurm/clusters/"+c.UUID, ""), slurmObject(c)
	}},
	// Networks: platform data, named by name. An attachment's writes name
	// its network; the management roles of a node name the node.
	"POST /api/v1/networks": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/networks", auditNetworkBody("store"))
		return rec, store.AuditObject{Kind: store.AuditObjectNetwork, ID: createdID(rec), Name: "store"}
	}},
	"PUT /api/v1/networks/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.network(t, auditNetworkBody("store"))
		return rig.request(http.MethodPut, "/api/v1/networks/"+id, auditNetworkBody("store-2")), store.AuditObject{Kind: store.AuditObjectNetwork, ID: id, Name: "store-2"}
	}},
	"DELETE /api/v1/networks/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.network(t, auditNetworkBody("store"))
		return rig.request(http.MethodDelete, "/api/v1/networks/"+id, ""), networkObject(id, "store")
	}},
	"POST /api/v1/networks/{id}/attachments": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.registeredNode(t)
		id := rig.network(t, auditNetworkBody("store"))
		return rig.request(http.MethodPost, "/api/v1/networks/"+id+"/attachments", `{"node_uuid":"`+n.UUID+`"}`), networkObject(id, "store")
	}},
	"PUT /api/v1/networks/{id}/attachments/{attachmentID}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.registeredNode(t)
		id := rig.network(t, auditNetworkBody("store"))
		att := rig.attachment(t, id, &store.NetworkAttachment{NodeID: n.ID})
		return rig.request(http.MethodPut, "/api/v1/networks/"+id+"/attachments/"+att, `{"interface":"eth1"}`), networkObject(id, "store")
	}},
	"PUT /api/v1/networks/{id}/attachments/{attachmentID}/label": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.network(t, auditNetworkBody("store"))
		att := rig.attachment(t, id, &store.NetworkAttachment{LabelKey: "pool", LabelValue: "a"})
		return rig.request(http.MethodPut, "/api/v1/networks/"+id+"/attachments/"+att+"/label", `{"label_key":"pool","label_value":"b"}`), networkObject(id, "store")
	}},
	"DELETE /api/v1/networks/{id}/attachments/{attachmentID}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.network(t, auditNetworkBody("store"))
		att := rig.attachment(t, id, &store.NetworkAttachment{LabelKey: "pool", LabelValue: "a"})
		return rig.request(http.MethodDelete, "/api/v1/networks/"+id+"/attachments/"+att, ""), networkObject(id, "store")
	}},
	"POST /api/v1/networks/{id}/attachments/batch": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		acceleratorNodes(t, &networkAPI{t: t, store: rig.st})
		id := rig.network(t, `{"name":"npu","roles":["compute"],"type":"accelerator_rdma"}`)
		return rig.request(http.MethodPost, "/api/v1/networks/"+id+"/attachments/batch", `{"node_uuids":["npu-1"]}`), networkObject(id, "npu")
	}},
	"POST /api/v1/networks/{id}/hcas": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		acceleratorNodes(t, &networkAPI{t: t, store: rig.st})
		id := rig.network(t, `{"name":"npu","roles":["compute"],"type":"accelerator_rdma"}`)
		if rec := rig.request(http.MethodPost, "/api/v1/networks/"+id+"/attachments/batch", `{"node_uuids":["npu-2"]}`); rec.Code != http.StatusOK {
			t.Fatalf("attach = %d %s", rec.Code, rec.Body)
		}
		return rig.request(http.MethodPost, "/api/v1/networks/"+id+"/hcas", `{"op":"add","node_uuid":"npu-2","hca":"npu6"}`), networkObject(id, "npu")
	}},
	// The management network has no row: id 0, without a name.
	"POST /api/v1/networks/{id}/tests": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		for uuid, ip := range map[string]string{"mgmt-a": "172.25.0.11", "mgmt-b": "172.25.0.12"} {
			if _, err := rig.st.RegisterNode(uuid, store.HashToken(uuid), uuid); err != nil {
				t.Fatal(err)
			}
			if err := rig.st.UpdateNodeStatus(uuid, proto.NodeStatus{Network: testManagement(ip)}); err != nil {
				t.Fatal(err)
			}
		}
		return rig.request(http.MethodPost, "/api/v1/networks/0/tests", `{"scope":"all"}`), store.AuditObject{Kind: store.AuditObjectNetwork, ID: "0"}
	}},
	"PUT /api/v1/nodes/{uuid}/management-roles": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.registeredNode(t)
		return rig.request(http.MethodPut, "/api/v1/nodes/"+n.UUID+"/management-roles", `{"roles_off":["compute"]}`), nodeObject(n)
	}},
	"PATCH /api/v1/nodes/management-roles": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.registeredNode(t)
		return rig.request(http.MethodPatch, "/api/v1/nodes/management-roles", `{"node_uuids":["`+n.UUID+`"],"deny":["compute"]}`), nodeObject(n)
	}},
	// A node's cards and runtime: the events name the node. The agent's
	// answer comes first; the write and its event follow it.
	"PUT /api/v1/nodes/{uuid}/gpus/scheduling": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.gpuNode(t)
		return rig.request(http.MethodPut, "/api/v1/nodes/"+n.UUID+"/gpus/scheduling", `{"uuid":"GPU-audit","scheduling":"stopped"}`), nodeObject(n)
	}},
	"PATCH /api/v1/nodes/{uuid}/accelerator": {deps: withAgentAnswer(`{"accelerator":"auto"}`), do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.gpuNode(t)
		return rig.request(http.MethodPatch, "/api/v1/nodes/"+n.UUID+"/accelerator", `{"accelerator":"auto"}`), nodeObject(n)
	}},
	"PATCH /api/v1/nodes/{uuid}/runtime": {deps: withAgentAnswer(`{"runtime":"docker"}`), do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.gpuNode(t)
		return rig.request(http.MethodPatch, "/api/v1/nodes/"+n.UUID+"/runtime", `{"runtime":"docker"}`), nodeObject(n)
	}},
	// Agent upgrade batches: named by id.
	"POST /api/v1/agent-upgrades": {deps: withAgentUpgrades, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/agent-upgrades", rig.agentUpgradeRequest(t))
		return rec, store.AuditObject{Kind: store.AuditObjectAgentUpgrade, ID: createdID(rec)}
	}},
	"POST /api/v1/agent-upgrades/{id}/stop": {deps: withAgentUpgrades, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.agentUpgrade(t)
		return rig.request(http.MethodPost, "/api/v1/agent-upgrades/"+id+"/stop", ""), store.AuditObject{Kind: store.AuditObjectAgentUpgrade, ID: id}
	}},
	"POST /api/v1/agent-upgrades/{id}/items/{uuid}/release": {deps: withAgentUpgrades, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.agentUpgrade(t)
		if err := rig.st.DB().Model(&store.AgentUpgradeItem{}).Where("node_uuid = ?", "upgrade-a").Update("phase", "unconfirmed").Error; err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodPost, "/api/v1/agent-upgrades/"+id+"/items/upgrade-a/release", `{"note":"checked the process ended"}`),
			store.AuditObject{Kind: store.AuditObjectAgentUpgrade, ID: id}
	}},
	"POST /api/v1/nodes": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/nodes", `{"name":"gpu-new","server_url":"https://gw.example:8800"}`)
		var out struct {
			Node struct {
				UUID string `json:"uuid"`
			} `json:"node"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, store.AuditObject{Kind: store.AuditObjectNode, ID: out.Node.UUID, Name: "gpu-new"}
	}},
}
