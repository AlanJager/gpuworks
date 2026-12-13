package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// failWrites makes every write statement on table fail while the test runs,
// as a database that refuses the write would.
func failWrites(t *testing.T, db *gorm.DB, table string) {
	t.Helper()
	fail := func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			_ = tx.AddError(errors.New("injected write failure"))
		}
	}
	const name = "test:fail_writes"
	if err := db.Callback().Delete().Before("gorm:delete").Register(name, fail); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Update().Before("gorm:update").Register(name, fail); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Callback().Delete().Remove(name)
		_ = db.Callback().Update().Remove(name)
	})
}

// A write that fails in its own transaction answers 500 and is recorded as
// failed, not as a refusal: deleting a Slurm entry with its nodes, and
// cancelling a model download. A refusal of the same writes stays 409.
//
//	go test -tags tenantguard ./internal/server/api -run TestAWriteThatFailsInItsTransactionIsRecordedFailed
func TestAWriteThatFailsInItsTransactionIsRecordedFailed(t *testing.T) {
	failed := func(t *testing.T, rig *auditRig, rec func() int) {
		t.Helper()
		before := len(rig.flushed())
		if code := rec(); code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", code)
		}
		got := rig.flushed()[before:]
		if len(got) != 1 || got[0].Result != store.AuditResultFailed || deref(got[0].Code) != "INTERNAL_ERROR" {
			t.Fatalf("events %+v, want one failed", got)
		}
	}
	t.Run("slurm entry with its nodes", func(t *testing.T) {
		rig := newAuditRig(t)
		c := rig.slurmCluster(t)
		node, err := rig.st.RegisterNode("gpu-1", store.HashToken("t"), "gpu-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := rig.st.DB().Model(&store.Node{}).Where("id = ?", node.ID).
			Updates(map[string]any{"slurm_cluster_id": c.ID, "slurm_node": "gpu-1", "state": store.NodeStateOffline}).Error; err != nil {
			t.Fatal(err)
		}
		failWrites(t, rig.st.DB(), "slurm_clusters")
		failed(t, rig, func() int {
			return rig.request(http.MethodDelete, "/api/v1/slurm/clusters/"+c.UUID+"?with_offline_nodes=true", "").Code
		})
		if _, err := rig.st.SlurmClusterByUUID(c.UUID); err != nil {
			t.Fatalf("entry after the failed write: %v", err)
		}
	})
	t.Run("model download cancel", func(t *testing.T) {
		rig := newAuditRig(t)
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
		failWrites(t, rig.st.DB(), "model_files")
		failed(t, rig, cancel)
	})
}

// A cancel of a benchmark run commits before it asks the agent to stop the
// execution. When the agent does not confirm, the answer is 503
// BENCHMARK_CANCEL_UNCONFIRMED and the request keeps the one ok event of the
// write that happened; the middleware adds no failed event for it.
//
//	go test -tags tenantguard ./internal/server/api -run TestACancelWhoseStopIsNotConfirmedKeepsItsOkEvent
func TestACancelWhoseStopIsNotConfirmedKeepsItsOkEvent(t *testing.T) {
	rig := newAuditRig(t, func(d *Deps) {
		d.CallNode = func(context.Context, string, string, any) (json.RawMessage, error) {
			return nil, errors.New("node not connected: agent-1")
		}
	})
	run, err := rig.st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(testAudit, &store.BenchmarkRun{Name: "bench", LoadOrigin: "agent-1", State: "running"}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	before := len(rig.flushed())
	rec := rig.request(http.MethodPost, fmt.Sprintf("/api/v1/benchmarks/%d/cancel", run.ID), "")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"`+ErrorBenchmarkCancelUnconfirmed+`"`) {
		t.Fatalf("cancel = %d %s, want 503 %s", rec.Code, rec.Body, ErrorBenchmarkCancelUnconfirmed)
	}
	got := rig.flushed()[before:]
	if len(got) != 1 || got[0].Result != store.AuditResultOK || deref(got[0].ObjectKind) != store.AuditObjectBenchmark || deref(got[0].ObjectID) != fmt.Sprint(run.ID) {
		t.Fatalf("events %+v, want the cancel's one ok event on the run", got)
	}
}
