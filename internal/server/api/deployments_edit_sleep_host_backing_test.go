package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// hostBackingDeployment is a deployment created on hostBackingFixture's
// node with sleep off, on a host with the memory to spare.
func hostBackingDeployment(t *testing.T, h *apiHandlers, modelID uint) uint {
	t.Helper()
	h.d.MetricsLatest = metricsFor("host-node", 256*hostGiB, 7*hostGiB)
	body := fmt.Sprintf(`{"name":"hy-edit","model_id":%d,"node_uuid":"host-node","engine":"vllm","image":"example/vllm:test","quick_params":{"max_model_len":512}}`, modelID)
	created := httptest.NewRecorder()
	h.createDeployment(created, httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body)))
	var deployment struct {
		ID uint `json:"id"`
	}
	if created.Code != http.StatusCreated || json.Unmarshal(created.Body.Bytes(), &deployment) != nil || deployment.ID == 0 {
		t.Fatalf("create=%d: %s", created.Code, created.Body.String())
	}
	return deployment.ID
}

// An edit that turns sleep on asks the question a create asks: on Hygon the
// sleepable engine keeps host memory behind its share of the card, and a
// host that cannot back it is refused before the edit is saved. Before, the
// edit saved and restarted the deployment, and the engine was killed for
// memory at each start (GWKS-622). The edit and its preview answer the same
// code with the same params as a create.
func TestEditTurningSleepOnRefusesWhatTheHostCannotBack(t *testing.T) {
	h, modelID := hostBackingFixture(t, "hygon", "K100_AI")
	id := hostBackingDeployment(t, h, modelID)
	h.d.MetricsLatest = metricsFor("host-node", 62*hostGiB, 7*hostGiB)
	const wantParams = `{"available_gib":"55.0","need_gib":"65.6","node":"host-node","vendor":"Hygon"}`

	draft, _ := getDraft(t, h, id)
	edit := draft.Deployment
	edit.Sleepable = true
	for _, dryRun := range []bool{true, false} {
		status, body := putEdit(t, h, id, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision}, dryRun)
		var refusal struct {
			Code   string          `json:"code"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal([]byte(body), &refusal); err != nil {
			t.Fatalf("%v: %s", err, body)
		}
		if status != http.StatusConflict || refusal.Code != "SLEEP_HOST_BACKING_INSUFFICIENT" || string(refusal.Params) != wantParams {
			t.Fatalf("edit (dry run %v) = %d %s, want 409 SLEEP_HOST_BACKING_INSUFFICIENT with %s", dryRun, status, body, wantParams)
		}
	}
	if row, _ := h.d.Store.GetDeployment(id); row.Sleepable {
		t.Fatal("a refused edit turned sleep on")
	}
	for _, code := range deploymentEventCodes(t, h.d.Store, id) {
		if code == store.EventDeploymentEdited {
			t.Fatal("a refused edit was recorded")
		}
	}

	// The edit's preview (evaluate with the deployment's id) says the same,
	// on the sleep switch.
	preview, err := json.Marshal(edit)
	if err != nil {
		t.Fatal(err)
	}
	wire := evaluateWire(t, h, fmt.Sprintf(`%s,"deployment_id":%d}`, strings.TrimSuffix(string(preview), "}"), id))
	var fieldErrors []struct {
		Field  string          `json:"field"`
		Code   string          `json:"code"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(wire["errors"], &fieldErrors); err != nil {
		t.Fatalf("errors = %s: %v", wire["errors"], err)
	}
	if len(fieldErrors) != 1 || fieldErrors[0].Field != "sleepable" || fieldErrors[0].Code != "SLEEP_HOST_BACKING_INSUFFICIENT" || string(fieldErrors[0].Params) != wantParams {
		t.Fatalf("edit preview errors = %s, want one SLEEP_HOST_BACKING_INSUFFICIENT on sleepable with %s", wire["errors"], wantParams)
	}

	// A host with the memory takes the same edit.
	h.d.MetricsLatest = metricsFor("host-node", 256*hostGiB, 7*hostGiB)
	if status, body := putEdit(t, h, id, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision}, false); status != http.StatusOK {
		t.Fatalf("edit on a host with the memory = %d %s", status, body)
	}
	if row, _ := h.d.Store.GetDeployment(id); !row.Sleepable {
		t.Fatal("the edit did not turn sleep on")
	}
}

// A deployment that already sleeps is not asked again by an edit of other
// fields: its own engine holds the host memory the node no longer has.
func TestEditOfASleepableDeploymentIsNotAskedForHostBackingAgain(t *testing.T) {
	h, modelID := hostBackingFixture(t, "hygon", "K100_AI")
	id := hostBackingDeployment(t, h, modelID)
	draft, _ := getDraft(t, h, id)
	edit := draft.Deployment
	edit.Sleepable = true
	if status, body := putEdit(t, h, id, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision}, false); status != http.StatusOK {
		t.Fatalf("turning sleep on = %d %s", status, body)
	}
	h.d.MetricsLatest = metricsFor("host-node", 256*hostGiB, 250*hostGiB)
	draft, _ = getDraft(t, h, id)
	if status, body := putEdit(t, h, id, dto.DeploymentEditRequest{Deployment: withExtra(draft.Deployment, "--custom-flag x"), BaseRevision: draft.Revision}, false); status != http.StatusOK {
		t.Fatalf("edit of a sleepable deployment on its full host = %d %s", status, body)
	}
}
