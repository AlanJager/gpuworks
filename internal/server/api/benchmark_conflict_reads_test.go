package api

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// benchmarkReads records, per table, how many statements a call ran against
// it and the most rows any one of them returned.
type benchmarkReads struct {
	mu         sync.Mutex
	statements map[string]int
	maxRows    map[string]int64
}

func (r *benchmarkReads) count(table string) (statements int, maxRows int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.statements[table], r.maxRows[table]
}

// recordBenchmarkReads counts the reads call runs on the store's tables. The
// table is the statement's own (GORM sets it from the model or Table), so a
// read of benchmark_runs is told apart from one of instances without parsing
// SQL text.
func recordBenchmarkReads(t *testing.T, st *store.Store, call func()) *benchmarkReads {
	t.Helper()
	reads := &benchmarkReads{statements: map[string]int{}, maxRows: map[string]int64{}}
	record := func(tx *gorm.DB) {
		if tx.Error != nil {
			return
		}
		table := tx.Statement.Table
		if table == "" {
			for _, name := range []string{"benchmark_runs", "instances"} {
				if strings.Contains(tx.Statement.SQL.String(), name) {
					table = name
				}
			}
		}
		reads.mu.Lock()
		reads.statements[table]++
		reads.maxRows[table] = max(reads.maxRows[table], tx.Statement.RowsAffected)
		reads.mu.Unlock()
	}
	const hook = "test:benchmark_conflict_reads"
	cb := st.DB().Callback()
	if err := cb.Query().After("gorm:query").Register(hook, record); err != nil {
		t.Fatal(err)
	}
	if err := cb.Row().After("gorm:row").Register(hook, record); err != nil {
		_ = cb.Query().Remove(hook)
		t.Fatal(err)
	}
	defer func() { _ = cb.Query().Remove(hook); _ = cb.Row().Remove(hook) }()
	call()
	return reads
}

// The history of finished runs only grows. Creating a run asks which active
// runs it would contend with, so what it reads must not grow with the
// history: no read of benchmark_runs returns more rows than there are active
// runs.
func TestBenchmarkCreateReadsOnlyTheActiveRuns(t *testing.T) {
	a := newBenchmarkAdmission(t, "benchmark_conflict_reads_history")
	deployment, node := a.managedTarget(t, "history-node")
	const finished = 300
	for i := 0; i < finished; i++ {
		a.activeRun(t, store.BenchmarkRun{Name: fmt.Sprintf("old-%d", i), TargetKind: "instance", DeploymentID: deployment.ID, InstanceUUID: "history-node-leader", LoadOrigin: node.UUID, State: "done"})
	}
	const active = 2
	a.activeRun(t, store.BenchmarkRun{Name: "running-here", TargetKind: "instance", DeploymentID: deployment.ID, InstanceUUID: "history-node-leader", LoadOrigin: node.UUID})
	a.activeRun(t, store.BenchmarkRun{Name: "pending-elsewhere", TargetKind: "external", LoadOrigin: "server", State: "pending"})

	var rec interface{ Result() *http.Response }
	reads := recordBenchmarkReads(t, a.store, func() {
		rec = a.create(t, conflictBody(deployment.ID, node.UUID, false))
	})
	if code := rec.Result().StatusCode; code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 for the run already measuring this node", code)
	}
	statements, most := reads.count("benchmark_runs")
	if statements == 0 {
		t.Fatal("the create read no benchmark run at all; the conflict check did not run")
	}
	if most > active {
		t.Fatalf("a read of benchmark_runs returned %d rows with %d finished and %d active runs; the conflict check must read only the active ones", most, finished, active)
	}
}

// Each active run's target node comes from its instance. They are read
// together, so the number of instance reads does not grow with the number of
// active runs, and the answer is the one a run-by-run lookup gave: the pinned
// instance's node, or, when the pinned instance is gone or none is pinned, the
// node of the deployment's newest rank 0 instance.
func TestBenchmarkConflictsReadTheTargetInstancesTogether(t *testing.T) {
	a := newBenchmarkAdmission(t, "benchmark_conflict_reads_instances")
	newDeployment, sharedNode := a.managedTarget(t, "shared-node")
	const others = 12
	var wantTargetNode []uint
	for i := 0; i < others; i++ {
		dep, err := a.store.CreateDeployment(&store.Deployment{Name: fmt.Sprintf("other-%d", i), ModelID: newDeployment.ModelID, ServedName: fmt.Sprintf("other-%d-served", i), State: "active"})
		if err != nil {
			t.Fatal(err)
		}
		// Even-numbered deployments run on the shared node, odd ones on a node
		// of their own, so half of the runs below contend for the node.
		nodeID := sharedNode.ID
		if i%2 == 1 {
			own, err := a.store.RegisterNode(fmt.Sprintf("own-%d", i), store.HashToken(fmt.Sprintf("token-own-%d", i)), fmt.Sprintf("own-%d", i))
			if err != nil {
				t.Fatal(err)
			}
			nodeID = own.ID
		}
		leader := fmt.Sprintf("other-%d-leader", i)
		if _, err := a.store.CreateInstance(&store.Instance{UUID: leader, DeploymentID: dep.ID, NodeID: nodeID, State: proto.InstRunning, APIPort: 32000 + i}); err != nil {
			t.Fatal(err)
		}
		run := store.BenchmarkRun{Name: fmt.Sprintf("run-%d", i), TargetKind: "instance", DeploymentID: dep.ID, LoadOrigin: fmt.Sprintf("origin-%d", i)}
		switch i % 3 {
		case 0:
			run.InstanceUUID = leader
		case 1:
			// The pinned instance is gone: the deployment's leader stands in.
			run.InstanceUUID = fmt.Sprintf("other-%d-removed", i)
		}
		a.activeRun(t, run)
		if nodeID == sharedNode.ID {
			wantTargetNode = append(wantTargetNode, uint(i))
		}
	}

	var conflicts []benchmarkConflict
	reads := recordBenchmarkReads(t, a.store, func() {
		conflicts = a.handlers.benchmarkConflicts("origin-new", "instance", newDeployment.ID, sharedNode.ID)
	})
	if statements, _ := reads.count("instances"); statements > 2 {
		t.Fatalf("finding the target nodes of %d active runs read instances %d times; read them together", others, statements)
	}
	got := map[string]string{}
	for i, conflict := range conflicts {
		// Newest first, as before: the refusal names the first one.
		if i > 0 && conflicts[i-1].RunID <= conflict.RunID {
			t.Fatalf("conflicts are not newest first: %+v", conflicts)
		}
		got[conflict.RunName] = conflict.Kind
	}
	if len(got) != len(wantTargetNode) {
		t.Fatalf("conflicts = %+v, want the %d runs on the shared node", conflicts, len(wantTargetNode))
	}
	for _, i := range wantTargetNode {
		if kind := got[fmt.Sprintf("run-%d", i)]; kind != benchmarkConflictTargetNode {
			t.Fatalf("run-%d kind = %q, want %q (conflicts=%+v)", i, kind, benchmarkConflictTargetNode, conflicts)
		}
	}
}
