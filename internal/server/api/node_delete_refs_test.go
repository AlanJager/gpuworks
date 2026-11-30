package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// DELETE /nodes/{uuid} refused because deployments use the node says which,
// and whether they can all go with it, before any agent is uninstalled; with
// delete_stopped_deployments the stopped, empty ones are deleted together with
// the node (GWKS-558).
func TestDeletingANodeListsTheDeploymentsThatUseIt(t *testing.T) {
	st, node := nodeDeleteFixture(t)
	uninstalls := 0
	h := apiHandlers{d: Deps{Store: st, NodeInstaller: nodeUninstallerStub{uninstall: func(context.Context, provision.SSHProbeRequest) error {
		uninstalls++
		return nil
	}}}}
	pinned, err := st.CreateDeployment(&store.Deployment{Name: "pinned", ServedName: "pinned", NodeID: node.ID, NodeIDs: fmt.Sprintf("[%d]", node.ID), State: store.DeployStopped})
	if err != nil {
		t.Fatal(err)
	}

	for _, query := range []string{"", "?force=true"} {
		rec := deleteNodeRequest(&h, node.UUID, query)
		want := fmt.Sprintf(`{"code":"NODE_IN_USE","error":"deployments use this node; stop or delete them first, or delete the node together with its stopped deployments","params":{"count":1,"deletable_with_deployments":true,"deployments":[{"id":%d,"instances":0,"name":"pinned","state":"stopped"}]}}`, pinned.ID)
		if rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != want {
			t.Fatalf("refusal %q = %d %s\nwant %s", query, rec.Code, rec.Body, want)
		}
	}
	if uninstalls != 0 {
		t.Fatal("a node deployments use had its agent uninstalled")
	}
	for _, bad := range []string{"?delete_stopped_deployments=maybe", "?delete_stopped_deployments=true&delete_stopped_deployments=false"} {
		if got := deleteNodeRequest(&h, node.UUID, bad); got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), `"field":"delete_stopped_deployments"`) {
			t.Fatalf("%s = %d %s", bad, got.Code, got.Body)
		}
	}

	// A deployment still running something on the node keeps it, and nothing
	// goes, even when asked.
	live, err := st.CreateDeployment(&store.Deployment{Name: "live", ServedName: "live", State: store.DeployActive})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&store.Instance{UUID: "live-1", DeploymentID: live.ID, NodeID: node.ID, State: "running"}); err != nil {
		t.Fatal(err)
	}
	refusal := fmt.Sprintf(`{"code":"NODE_IN_USE","error":"deployments use this node; stop or delete them first, or delete the node together with its stopped deployments","params":{"count":2,"deletable_with_deployments":false,"deployments":[{"id":%d,"instances":0,"name":"pinned","state":"stopped"},{"id":%d,"instances":1,"name":"live","state":"active"}]}}`, pinned.ID, live.ID)
	if got := deleteNodeRequest(&h, node.UUID, "?delete_stopped_deployments=true"); got.Code != http.StatusConflict || strings.TrimSpace(got.Body.String()) != refusal {
		t.Fatalf("with a live deployment = %d %s\nwant %s", got.Code, got.Body, refusal)
	}
	if _, err := st.GetDeployment(pinned.ID); err != nil || uninstalls != 0 {
		t.Fatalf("a refused deletion removed the stopped deployment (%v) or uninstalled the agent (%d)", err, uninstalls)
	}
	assertNodeDeleteImageRows(t, st, node, 1)

	if err := st.DeleteInstance("live-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteDeployment(live.ID); err != nil {
		t.Fatal(err)
	}
	rec := deleteNodeRequest(&h, node.UUID, "?delete_stopped_deployments=true")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"status":"deleted","agent_uninstalled":true}` || uninstalls != 1 {
		t.Fatalf("delete with deployments = %d %s (uninstalls %d)", rec.Code, rec.Body, uninstalls)
	}
	if _, err := st.GetDeployment(pinned.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the stopped deployment stayed: %v", err)
	}
	if _, err := st.NodeByUUID(node.UUID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the node stayed: %v", err)
	}
	if got := deleteNodeRequest(&h, node.UUID, ""); got.Code != http.StatusNotFound {
		t.Fatalf("deleting it again = %d", got.Code)
	}
}

// The route carries the parameter through its authentication: an
// unauthenticated request is refused before the handler.
func TestDeletingANodeWithItsDeploymentsRequiresAuthentication(t *testing.T) {
	rig := newTokenRig(t)
	t.Cleanup(func() { _ = rig.st.Close() })
	node, err := rig.st.RegisterNode("auth-node", store.HashToken("auth"), "auth-node")
	if err != nil {
		t.Fatal(err)
	}
	if got := rig.do("", http.MethodDelete, "/api/v1/nodes/"+node.UUID+"?delete_stopped_deployments=true", ""); got.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated = %d", got.Code)
	}
	if _, err := rig.st.NodeByUUID(node.UUID); err != nil {
		t.Fatalf("an unauthenticated request deleted the node: %v", err)
	}
}
