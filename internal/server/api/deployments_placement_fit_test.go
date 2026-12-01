package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The evaluation judges the create's rule on the pinned cards and answers it
// on placement.tp, with the figures (GWKS-589's two cards pinned on each of
// two nodes under tp 2). A degree left out is derived from the pins, so the
// pins are what runs.
func TestEvaluateJudgesTheDegreeAgainstThePinnedCards(t *testing.T) {
	r := newAutoRig(t, 2)
	evaluate := func(placement string) dto.EvaluateResponse {
		t.Helper()
		body := fmt.Sprintf(`{"model_id":%d,"engine":"vllm","image":"vllm/vllm-openai:v0.25.1","nnodes":2,"node_uuid":"au-1","node_uuids":["au-1","au-2"],"placement_mode":"manual","placement":%s,"quick_params":{"max_model_len":4096}}`, r.modelID, placement)
		status, _, resp := autoEvaluate(t, r, body)
		if status != http.StatusOK {
			t.Fatalf("evaluate %s = %d", placement, status)
		}
		return resp
	}
	refused := evaluate(`{"gpus":[0,1],"tp":2,"pp":1}`)
	if refused.OK || len(refused.Errors) != 1 {
		t.Fatalf("errors = %+v, want the one refusal", refused.Errors)
	}
	got := refused.Errors[0]
	want := `{"dp":1,"field":"placement.tp","gpus":2,"nnodes":2,"pinned":4,"pp":1,"required":2,"tp":2}`
	if params, _ := json.Marshal(got.Params); got.Field != "placement.tp" || got.Code != ErrorPlacementParallelCardsMismatch || string(params) != want {
		t.Fatalf("error = %+v, want %s on placement.tp with %s", got, ErrorPlacementParallelCardsMismatch, want)
	}
	derived := evaluate(`{"gpus":[0,1]}`)
	for _, item := range derived.Errors {
		if item.Code == ErrorPlacementParallelCardsMismatch {
			t.Fatalf("a degree derived from the pins was refused: %+v", item)
		}
	}
	if derived.Parallelism == nil || derived.Parallelism.TP*derived.Parallelism.PP != 4 || derived.Parallelism.GPUsPerNode != 2 {
		t.Fatalf("derived parallelism = %+v, want every pinned card (2 per node)", derived.Parallelism)
	}
}

// An edit judges the rule when it changes the placement; an edit of other
// fields saves a deployment whatever its pins, one stored with pins its
// degree does not fit included.
func TestEditJudgesTheDegreeAgainstThePinnedCards(t *testing.T) {
	h, st, modelID := twoCardFixture(t)
	status, body := createOnTwoCards(t, h, fmt.Sprintf(`{"name":"fit-edit","model_id":%d,"engine":"vllm","node_uuid":"two-card","image":"example/vllm:test","placement":{"gpus":[0,1],"tp":2},"quick_params":{}}`, modelID))
	if status != http.StatusCreated {
		t.Fatalf("create = %d %s", status, body)
	}
	var created struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, created.ID)
	edited := draft.Deployment
	edited.Placement = edited.Placement.Clone()
	edited.Placement.GPUs = []int{0}
	status, answer := putEdit(t, h, created.ID, map[string]any{"deployment": edited, "base_revision": draft.Revision, "apply": "none"}, true)
	var refusal struct {
		Code   string         `json:"code"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal([]byte(answer), &refusal); err != nil {
		t.Fatal(err)
	}
	if status != http.StatusBadRequest || refusal.Code != ErrorPlacementParallelCardsMismatch || refusal.Params["field"] != "placement.tp" {
		t.Fatalf("edit to one pinned card under tp 2 = %d %s", status, answer)
	}
	if row, err := st.GetDeployment(created.ID); err != nil || row.Placement != `{"gpus":[0,1],"tp":2}` {
		t.Fatalf("a refused edit stored %s (%v)", row.Placement, err)
	}
	// A row stored before the rule with pins its degree does not fit (one
	// card under tp 2) still takes an edit of another field.
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", created.ID).Update("placement", `{"gpus":[0],"tp":2}`).Error; err != nil {
		t.Fatal(err)
	}
	draft, _ = getDraft(t, h, created.ID)
	other := draft.Deployment
	other.StartTimeoutSec = 900
	if status, answer := putEdit(t, h, created.ID, map[string]any{"deployment": other, "base_revision": draft.Revision, "apply": "none"}, false); status != http.StatusOK {
		t.Fatalf("edit of start_timeout_sec on a row whose pins do not fit = %d %s", status, answer)
	}
	if row, err := st.GetDeployment(created.ID); err != nil || row.StartTimeoutSec != 900 || row.Placement != `{"gpus":[0],"tp":2}` {
		t.Fatalf("after the edit: timeout %d placement %s (%v)", row.StartTimeoutSec, row.Placement, err)
	}
}
