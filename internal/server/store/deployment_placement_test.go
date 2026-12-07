package store

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// A PD placement is written only while the stored one is still the one the
// caller read (ADR 0131 decision 3): a write judged against an earlier read
// is ErrStateChanged and leaves the newer placement, and a deleted
// deployment is ErrNotFound.
func TestSetDeploymentPlacementWritesOnlyOverWhatWasRead(t *testing.T) {
	st, err := Open(memdb.DSN(t, "store_set_placement_test"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, err := st.RegisterNode("placement-node", HashToken("placement-token"), "placement")
	if err != nil {
		t.Fatal(err)
	}
	const read = `{"pd":{"roles":{"prefill":{"units":[{"node_uuid":"a"},{"node_uuid":"a"}]}}}}`
	dep, err := st.CreateDeployment(&Deployment{ModelID: 1, NodeID: node.ID, State: "active", Replicas: 1, Placement: read})
	if err != nil {
		t.Fatal(err)
	}
	const shrunk = `{"pd":{"roles":{"prefill":{"units":[{"node_uuid":"a"}]}}}}`
	if err := st.SetDeploymentPlacement(dep.ID, read, shrunk, "[1]", node.ID); err != nil {
		t.Fatalf("write over what was read = %v", err)
	}
	// A second write judged against the same earlier read.
	const stale = `{"pd":{"roles":{"prefill":{"units":[{"node_uuid":"a"},{"node_uuid":"b"}]}}}}`
	if err := st.SetDeploymentPlacement(dep.ID, read, stale, "[1,2]", node.ID); !errors.Is(err, ErrStateChanged) {
		t.Fatalf("write over a stale read = %v, want ErrStateChanged", err)
	}
	got, err := st.GetDeployment(dep.ID)
	if err != nil || got.Placement != shrunk || got.NodeIDs != "[1]" {
		t.Fatalf("stored = %+v, %v; want the first write's placement", got, err)
	}
	if err := st.DeleteDeployment(dep.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDeploymentPlacement(dep.ID, shrunk, stale, "[1,2]", node.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("write to a deleted deployment = %v, want ErrNotFound", err)
	}
}
