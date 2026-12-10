package api

import (
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenantCatalog' ./internal/server/api/

// catalogTenantRig is a router with a second tenant, whose administrator
// and member sign in with sessions, and a node of the platform's fleet that
// reports an AMD card and is online.
type catalogTenantRig struct {
	*tokenRig
	admin2, member2 string
	node            *store.Node
}

func newCatalogTenantRig(t *testing.T) *catalogTenantRig {
	t.Helper()
	rig := newTokenRig(t, func(d *Deps) { d.Online = func(string) bool { return true } })
	t.Cleanup(func() { _ = rig.st.Close() })
	if err := rig.st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	node, err := rig.st.RegisterNode("fleet-node", store.HashToken("token"), "fleet-node")
	if err != nil {
		t.Fatal(err)
	}
	if err := rig.st.UpdateNodeStatus(node.UUID, proto.NodeStatus{GPUs: []proto.GPUInfo{{Index: 0, UUID: "amd-card", Vendor: "amd", Name: "Radeon 8060S", ArchID: "gfx1151", Healthy: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := rig.st.SetNodeState(node.UUID, store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	return &catalogTenantRig{
		tokenRig: rig,
		admin2:   tenantSession(t, rig, 2, "t2-admin", auth.RoleAdmin),
		member2:  tenantSession(t, rig, 2, "t2-member", "user"),
		node:     node,
	}
}

// The template catalog is the platform's and the same for every tenant, so
// a second tenant's administrator and member read it as the default
// tenant's callers do, compatibility with the fleet's online cards included
// (ADR 0136 "后果"). Scoping that compatibility to one node reads the node,
// so node_uuid takes nodes.read too, which no caller outside the default
// tenant has: the answer is the same 403 for a node that exists and for one
// that does not, and never says whether a node is online.
func TestTenantCatalogTemplatesAreReadWithoutANodeScope(t *testing.T) {
	rig := newCatalogTenantRig(t)
	if err := rig.st.ReconcileInferenceCatalog([]store.InferenceModel{templateSupportFixture()}); err != nil {
		t.Fatal(err)
	}
	const compat = "/api/v1/inference-templates/index?compatibility=detected&vendor=amd"
	index := func(bearer, path string) (int, string) {
		rec := rig.do(bearer, http.MethodGet, path, "")
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	_, platform := index(rig.session, compat)
	if !strings.Contains(platform, `"model_id":"acme/hardware-support"`) || !strings.Contains(platform, `"detected_compatible":true`) {
		t.Fatalf("the default tenant's index = %s", platform)
	}
	for name, bearer := range map[string]string{"admin": rig.admin2, "member": rig.member2} {
		if code, body := index(bearer, compat); code != http.StatusOK || body != platform {
			t.Errorf("tenant 2 %s: index = %d %s, want the default tenant's answer %s", name, code, body, platform)
		}
		// The refusal comes first: a filter the index would turn down does
		// not change it.
		for _, path := range []string{compat + "&node_uuid=" + rig.node.UUID, compat + "&node_uuid=missing", "/api/v1/inference-templates/index?compatibility=detected&vendor=bogus&node_uuid=missing"} {
			code, body := index(bearer, path)
			if want := `{"code":"ACTION_NOT_ALLOWED","error":"this action is not allowed to the caller","params":{"action":"nodes.read"}}`; code != http.StatusForbidden || body != want {
				t.Errorf("tenant 2 %s: GET %s = %d %s, want 403 %s", name, path, code, body, want)
			}
		}
		for _, path := range []string{
			"/api/v1/inference-templates/summary",
			"/api/v1/inference-templates/chips",
			"/api/v1/inference-templates/my-chips",
			"/api/v1/inference-templates/organizations",
			"/api/v1/inference-templates/model/acme/hardware-support",
		} {
			if code, body := index(bearer, path); code != http.StatusOK {
				t.Errorf("tenant 2 %s: GET %s = %d %s", name, path, code, body)
			}
		}
	}
	// The default tenant's callers keep the node scope.
	if code, body := index(rig.session, compat+"&node_uuid="+rig.node.UUID); code != http.StatusOK || body != platform {
		t.Errorf("the default tenant's index scoped to its node = %d %s, want %s", code, body, platform)
	}
	if code, body := index(rig.session, compat+"&node_uuid=missing"); code != http.StatusNotFound {
		t.Errorf("the default tenant's index scoped to a missing node = %d %s, want 404", code, body)
	}
}
