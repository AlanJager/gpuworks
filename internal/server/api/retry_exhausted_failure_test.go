package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// failedAttempts writes n failed leader rows, oldest first; coded rows carry
// a runtime failure as an agent reports it, uncoded ones only a message.
func failedAttempts(t *testing.T, st *store.Store, base store.Instance, n int, coded bool) *store.Instance {
	t.Helper()
	exit := 1
	var newest *store.Instance
	for i := 0; i < n; i++ {
		row := base
		row.UUID = fmt.Sprintf("%s-%d", base.UUID, i)
		row.State = proto.InstStarting
		if _, err := st.CreateInstance(&row); err != nil {
			t.Fatal(err)
		}
		message := fmt.Sprintf("container exited (code 1): AssertionError %d", i)
		if coded {
			failure := proto.RuntimeFailure{Code: proto.ErrorContainerExited, ExitCode: &exit, Phase: proto.PhaseHealthCheck,
				Causes: []proto.FailureCause{{Code: "KV_OFFLOAD_UNSUPPORTED"}}}
			if err := st.SetInstanceFailed(row.UUID, failure, message); err != nil {
				t.Fatal(err)
			}
		} else if err := st.DB().Model(&store.Instance{}).Where("uuid = ?", row.UUID).Updates(map[string]any{"state": proto.InstFailed, "message": message}).Error; err != nil {
			t.Fatal(err)
		}
		if err := st.DB().Model(&store.Instance{}).Where("uuid = ?", row.UUID).Update("created_at", time.Now().Add(time.Duration(i)*time.Second)).Error; err != nil {
			t.Fatal(err)
		}
		newest = &row
	}
	return newest
}

// The give-up notice of an ordinary deployment carries the newest attempt's
// coded reason next to its English message, in the shape an instance's
// runtime_failure has, so the console words it in the reader's language.
func TestRetryExhaustedCarriesTheNewestAttemptsCodedFailure(t *testing.T) {
	h, st, created := createPDForOps(t)
	pd := mustDeployment(t, st, created.ID)
	plain, err := st.CreateDeployment(&store.Deployment{Name: "plain", ServedName: "plain", State: "active", NodeID: pd.NodeID, Replicas: 1})
	if err != nil {
		t.Fatal(err)
	}
	newest := failedAttempts(t, st, store.Instance{UUID: "plain-attempt", DeploymentID: plain.ID, NodeID: plain.NodeID}, 3, true)
	st.AddInstanceEventCode(newest, store.EventKindSchedule, store.EventUnitRetryExhausted, map[string]any{"attempts": 3})

	raw, _ := json.Marshal(h.deploymentDTO(mustDeployment(t, st, plain.ID), true))
	want := `"retry_exhausted":{"index":0,"failed_attempts":3,"last_failure":"container exited (code 1): AssertionError 2",` +
		`"last_runtime_failure":{"code":"CONTAINER_EXITED","params":{`
	if !strings.Contains(string(raw), want) {
		t.Fatalf("wire deployment = %s\nwant it to contain %s", raw, want)
	}
	var out struct {
		RetryExhausted struct {
			LastRuntimeFailure struct {
				Code    string         `json:"code"`
				Message string         `json:"message"`
				Params  map[string]any `json:"params"`
			} `json:"last_runtime_failure"`
		} `json:"retry_exhausted"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	failure := out.RetryExhausted.LastRuntimeFailure
	causes, _ := failure.Params["causes"].([]any)
	if failure.Message != "container exited (code 1): AssertionError 2" || failure.Params["exit_code"] != float64(1) || len(causes) != 1 ||
		causes[0].(map[string]any)["code"] != "KV_OFFLOAD_UNSUPPORTED" {
		t.Fatalf("last_runtime_failure = %+v", failure)
	}
}

// An attempt without a coded reason (an older agent's report) gives a notice
// with its message only: last_runtime_failure is absent, not empty.
func TestRetryExhaustedOfAnUncodedAttemptHasNoRuntimeFailure(t *testing.T) {
	h, st, created := createPDForOps(t)
	pd := mustDeployment(t, st, created.ID)
	plain, err := st.CreateDeployment(&store.Deployment{Name: "plain", ServedName: "plain", State: "active", NodeID: pd.NodeID, Replicas: 1})
	if err != nil {
		t.Fatal(err)
	}
	newest := failedAttempts(t, st, store.Instance{UUID: "plain-attempt", DeploymentID: plain.ID, NodeID: plain.NodeID}, 3, false)
	st.AddInstanceEventCode(newest, store.EventKindSchedule, store.EventUnitRetryExhausted, map[string]any{"attempts": 3})

	raw, _ := json.Marshal(h.deploymentDTO(mustDeployment(t, st, plain.ID), true))
	if !strings.Contains(string(raw), `"retry_exhausted":{"index":0,"failed_attempts":3,"last_failure":"container exited (code 1): AssertionError 2"}`) {
		t.Fatalf("wire deployment = %s", raw)
	}
}

// A PD unit's spent budget carries its newest attempt's coded reason too.
func TestPDUnitAttemptsCarryTheNewestCodedFailure(t *testing.T) {
	h, st, created := createPDForOps(t)
	dep := mustDeployment(t, st, created.ID)
	nodeA, err := st.NodeByUUID("pd-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&store.Instance{UUID: "healthy", DeploymentID: dep.ID, NodeID: nodeA.ID, GPUIndexes: "[0]", State: proto.InstRunning, Role: "prefill"}); err != nil {
		t.Fatal(err)
	}
	newest := failedAttempts(t, st, store.Instance{UUID: "attempt", DeploymentID: dep.ID, NodeID: nodeA.ID, GPUIndexes: "[1]", Role: "prefill"}, 3, true)
	st.AddInstanceEventCode(newest, store.EventKindSchedule, store.EventUnitRetryExhausted, map[string]any{"attempts": 3})

	unit := h.deploymentDTO(dep, true).PD.Roles[1].Units[1]
	raw, _ := json.Marshal(unit)
	for _, key := range []string{`"last_failure":"container exited (code 1): AssertionError 2"`, `"last_runtime_failure":{"code":"CONTAINER_EXITED"`, `"retry_exhausted":true`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("wire unit %s lacks %s", raw, key)
		}
	}
	if healthy, _ := json.Marshal(h.deploymentDTO(dep, true).PD.Roles[1].Units[0]); strings.Contains(string(healthy), "last_runtime_failure") {
		t.Fatalf("a unit without failed attempts carries a failure: %s", healthy)
	}
}

// The scheduling history words a rebuild or a give-up from the coded reason
// its entry carries, as the deployment timeline does: the stored failure
// becomes the product message the console renders.
func TestSchedulingHistoryRendersTheCodedFailureOfAnAttempt(t *testing.T) {
	rig := newScheduleRig(t)
	exit := 1
	failure := &proto.RuntimeFailure{Code: proto.ErrorContainerExited, ExitCode: &exit, Causes: []proto.FailureCause{{Code: "KV_OFFLOAD_UNSUPPORTED"}}}
	failed := &store.Instance{UUID: "attempt-1", DeploymentID: rig.multi.ID}
	rig.st.AddInstanceEventCode(failed, store.EventKindSchedule, store.EventUnitRetryExhausted,
		store.WithEventFailure(map[string]any{"attempts": 3, "reason": "container exited (code 1): AssertionError"}, failure))

	status, items, body := rig.history(t, rig.session, "")
	if status != http.StatusOK || len(items) != 1 {
		t.Fatalf("history = %d %s", status, body)
	}
	params, _ := items[0]["params"].(map[string]any)
	rendered, _ := params["failure"].(map[string]any)
	inner, _ := rendered["params"].(map[string]any)
	causes, _ := inner["causes"].([]any)
	if rendered["code"] != "CONTAINER_EXITED" || rendered["message"] != "container exited (code 1): AssertionError" ||
		inner["exit_code"] != float64(1) || len(causes) != 1 || params["reason"] != "container exited (code 1): AssertionError" {
		t.Fatalf("history entry params = %v", params)
	}
}
