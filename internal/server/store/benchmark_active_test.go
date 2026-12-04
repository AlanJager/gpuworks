package store

import (
	"fmt"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The active runs are found over the state index and their instances over
// the instance indexes: no read walks a whole table, so the cost of creating
// a run stays with the runs still active as the history grows.
func TestActiveBenchmarkRunsReadOverIndexes(t *testing.T) {
	s, err := Open(memdb.DSN(t, "active_benchmark_runs_plans"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	node, err := s.RegisterNode("plan-node", HashToken("plan-node"), "plan-node")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := s.CreateDeployment(&Deployment{Name: "plan", ServedName: "plan-served", State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInstance(&Instance{UUID: "plan-leader", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if _, err := s.CreateBenchmarkRun(&BenchmarkRun{Name: fmt.Sprintf("old-%d", i), TargetKind: "instance", DeploymentID: dep.ID, InstanceUUID: "plan-leader", State: "done"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CreateBenchmarkRun(&BenchmarkRun{Name: "pinned", TargetKind: "instance", DeploymentID: dep.ID, InstanceUUID: "plan-leader", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateBenchmarkRun(&BenchmarkRun{Name: "unpinned", TargetKind: "instance", DeploymentID: dep.ID, State: "pending"}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Exec("ANALYZE").Error; err != nil {
		t.Fatal(err)
	}

	var runs []ActiveBenchmarkRun
	plans := executedPlans(t, s.db, func() {
		runs, err = s.ActiveBenchmarkRuns()
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[0].Name != "unpinned" || runs[1].Name != "pinned" || runs[0].TargetNodeID != node.ID || runs[1].TargetNodeID != node.ID {
		t.Fatalf("runs = %+v, want unpinned then pinned, both on node %d", runs, node.ID)
	}
	if len(plans) != 3 {
		t.Fatalf("ran %d reads, want the active runs, the pinned instances and the deployments' leaders: %+v", len(plans), plans)
	}
	for _, plan := range plans {
		for _, table := range []string{"benchmark_runs", "instances"} {
			if plan.scans(table) {
				t.Fatalf("%s walks the whole of %s: %v", plan.SQL, table, plan.Plan)
			}
		}
	}
	if !plans[0].uses("idx_benchmark_runs_state") {
		t.Fatalf("the active runs are not read over the state index: %s %v", plans[0].SQL, plans[0].Plan)
	}
}

// A run whose pinned instance is gone, or that pinned none, is measuring the
// deployment's newest rank 0 instance; an external target and a deployment
// with no instance left have no node.
func TestActiveBenchmarkRunsResolveTheTargetNode(t *testing.T) {
	s, err := Open(memdb.DSN(t, "active_benchmark_runs_nodes"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	nodes := make([]*Node, 3)
	for i := range nodes {
		if nodes[i], err = s.RegisterNode(fmt.Sprintf("n%d", i), HashToken(fmt.Sprintf("n%d", i)), fmt.Sprintf("n%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	dep, err := s.CreateDeployment(&Deployment{Name: "d", ServedName: "d-served", State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	empty, err := s.CreateDeployment(&Deployment{Name: "empty", ServedName: "empty-served", State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []Instance{
		{UUID: "pinned", DeploymentID: dep.ID, NodeID: nodes[0].ID, NodeRank: 1},
		{UUID: "old-leader", DeploymentID: dep.ID, NodeID: nodes[1].ID},
		{UUID: "worker", DeploymentID: dep.ID, NodeID: nodes[0].ID, NodeRank: 1},
		{UUID: "new-leader", DeploymentID: dep.ID, NodeID: nodes[2].ID},
	} {
		if _, err := s.CreateInstance(&in); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]uint{}
	for _, c := range []struct {
		run  BenchmarkRun
		node uint
	}{
		{BenchmarkRun{Name: "pinned", TargetKind: "instance", DeploymentID: dep.ID, InstanceUUID: "pinned"}, nodes[0].ID},
		{BenchmarkRun{Name: "pinned-gone", TargetKind: "instance", DeploymentID: dep.ID, InstanceUUID: "gone"}, nodes[2].ID},
		{BenchmarkRun{Name: "unpinned", TargetKind: "instance", DeploymentID: dep.ID}, nodes[2].ID},
		{BenchmarkRun{Name: "no-instance-left", TargetKind: "instance", DeploymentID: empty.ID}, 0},
		{BenchmarkRun{Name: "external", TargetKind: "external", InstanceUUID: "pinned"}, 0},
		{BenchmarkRun{Name: "finished", TargetKind: "instance", DeploymentID: dep.ID, State: "failed"}, 0},
	} {
		run := c.run
		if run.State == "" {
			run.State = "running"
		}
		if _, err := s.CreateBenchmarkRun(&run); err != nil {
			t.Fatal(err)
		}
		if run.State == "running" {
			want[run.Name] = c.node
		}
	}
	runs, err := s.ActiveBenchmarkRuns()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]uint{}
	for _, run := range runs {
		got[run.Name] = run.TargetNodeID
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("target nodes = %v, want %v", got, want)
	}
}
