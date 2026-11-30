package store

import (
	"errors"
	"fmt"
	"testing"
)

// A node a deployment names among its nodes, or runs an instance on, is not
// deleted, even when nothing runs there; the refusal lists those deployments
// and whether they can all go with the node. With withIdleDeployments the
// stopped, empty ones go in the same transaction; any other keeps every row
// (GWKS-558).
func TestDeletingANodeListsTheDeploymentsThatUseIt(t *testing.T) {
	st := newTestStore(t)
	node, err := st.RegisterNode("used-node", HashToken("used"), "used-node")
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.RegisterNode("other-node", HashToken("other"), "other-node")
	if err != nil {
		t.Fatal(err)
	}
	pinned, _ := st.CreateDeployment(&Deployment{Name: "pinned", ServedName: "pinned", NodeID: node.ID, State: DeployStopped})
	distributed, _ := st.CreateDeployment(&Deployment{Name: "distributed", ServedName: "distributed", NodeID: other.ID, NodeIDs: jsonUintList(other.ID, node.ID), State: DeployStopped})
	elsewhere, _ := st.CreateDeployment(&Deployment{Name: "elsewhere", ServedName: "elsewhere", NodeID: other.ID, NodeIDs: jsonUintList(other.ID), State: DeployActive})

	refusal := func(err error) *NodeReferenceError {
		t.Helper()
		var refused *NodeReferenceError
		if !errors.As(err, &refused) || !errors.Is(err, ErrReferenced) {
			t.Fatalf("err = %v, want a *NodeReferenceError", err)
		}
		return refused
	}
	ids := func(refs []DeploymentReference) []uint {
		out := make([]uint, len(refs))
		for i, ref := range refs {
			out[i] = ref.ID
		}
		return out
	}

	refused := refusal(st.DeleteNode(node.UUID))
	if got := ids(refused.Deployments); len(got) != 2 || got[0] != pinned.ID || got[1] != distributed.ID || !refused.AllIdle() {
		t.Fatalf("refusal = %+v, want the two stopped deployments that name the node, all idle", refused.Deployments)
	}

	// An instance of a deployment that does not name the node still keeps
	// it, and makes the deployments not all idle.
	if _, err := st.CreateInstance(&Instance{UUID: "elsewhere-1", DeploymentID: elsewhere.ID, NodeID: node.ID, State: "running"}); err != nil {
		t.Fatal(err)
	}
	// A stopped deployment with a row left is still tearing down.
	if _, err := st.CreateInstance(&Instance{UUID: "distributed-1", DeploymentID: distributed.ID, NodeID: other.ID, State: "stopped"}); err != nil {
		t.Fatal(err)
	}
	_, err = st.DeleteNodeAndDeployments(node.UUID, true)
	refused = refusal(err)
	if got := ids(refused.Deployments); len(got) != 3 || refused.AllIdle() {
		t.Fatalf("refusal = %+v, want three deployments, not all idle", refused.Deployments)
	}
	for _, ref := range refused.Deployments {
		if ref.ID == distributed.ID && ref.Instances != 1 || ref.ID == elsewhere.ID && (ref.Instances != 1 || ref.State != DeployActive) {
			t.Fatalf("reference %+v miscounted", ref)
		}
	}
	for _, id := range []uint{pinned.ID, distributed.ID, elsewhere.ID} {
		if _, err := st.GetDeployment(id); err != nil {
			t.Fatalf("a refused deletion removed deployment %d: %v", id, err)
		}
	}
	if _, err := st.NodeByUUID(node.UUID); err != nil {
		t.Fatalf("a refused deletion removed the node: %v", err)
	}

	for _, uuid := range []string{"elsewhere-1", "distributed-1"} {
		if err := st.DeleteInstance(uuid); err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := st.DeleteNodeAndDeployments(node.UUID, true)
	if err != nil || len(deleted) != 2 {
		t.Fatalf("delete with the stopped deployments = %+v, %v", deleted, err)
	}
	if _, err := st.NodeByUUID(node.UUID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("node = %v, want it gone", err)
	}
	for _, id := range []uint{pinned.ID, distributed.ID} {
		if _, err := st.GetDeployment(id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("deployment %d = %v, want it gone with the node", id, err)
		}
	}
	if _, err := st.GetDeployment(elsewhere.ID); err != nil {
		t.Fatalf("a deployment that did not use the node went with it: %v", err)
	}
	if err := st.DeleteNode(other.UUID); err == nil {
		t.Fatal("the node an active deployment names was deleted")
	}
}

// An unreadable node list names every node: it cannot say it does not use
// this one.
func TestAnUnreadableNodeListKeepsTheNode(t *testing.T) {
	st := newTestStore(t)
	node, err := st.RegisterNode("any-node", HashToken("any"), "any-node")
	if err != nil {
		t.Fatal(err)
	}
	broken, _ := st.CreateDeployment(&Deployment{Name: "broken", ServedName: "broken", NodeIDs: "{not json", State: DeployStopped})
	var refused *NodeReferenceError
	if err := st.DeleteNode(node.UUID); !errors.As(err, &refused) || len(refused.Deployments) != 1 || refused.Deployments[0].ID != broken.ID {
		t.Fatalf("err = %v, want the deployment with the unreadable list named", err)
	}
}

func jsonUintList(ids ...uint) string {
	out := "["
	for i, id := range ids {
		if i > 0 {
			out += ","
		}
		out += fmt.Sprint(id)
	}
	return out + "]"
}
