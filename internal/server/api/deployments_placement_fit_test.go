package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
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

// On one node the pinned cards are a pool, not a reservation (user decision
// 2026-12-01, option B): a degree that fits within them is accepted with a
// spare card - three pinned, tp 2, one replica - and how many replicas the
// pool holds stays GWKS-572's PINNED_GPUS_TOO_FEW. A degree that needs more
// cards than are pinned is still refused.
func TestASingleNodeDegreeNeedsNoMoreThanThePinnedCards(t *testing.T) {
	h, st, modelID := twoCardFixture(t)
	card := func(index int) proto.GPUInfo {
		return proto.GPUInfo{Index: index, Name: "NVIDIA RTX 4090", Vendor: "nvidia", ArchID: "sm_89", ComputeCapability: "8.9", MemoryTotalBytes: 24 << 30, Healthy: true}
	}
	if err := st.UpdateNodeStatus("two-card", proto.NodeStatus{
		Sys:  proto.SysInfo{Hostname: "two-card", Arch: "amd64", GPUVendor: "nvidia", Framework: "cuda", FrameworkVersion: "12.4"},
		GPUs: []proto.GPUInfo{card(0), card(1), card(2)},
	}); err != nil {
		t.Fatal(err)
	}
	body := func(name, placement, shape string) string {
		return fmt.Sprintf(`{"name":%q,"served_name":%q,"model_id":%d,"engine":"vllm","node_uuid":"two-card","image":"example/vllm:test","placement":%s,"quick_params":{}%s}`, name, name, modelID, placement, shape)
	}
	if status, answer := createOnTwoCards(t, h, body("spare-card", `{"gpus":[0,1,2],"tp":2}`, `,"replicas":1`)); status != http.StatusCreated {
		t.Fatalf("three pins, tp 2, one replica = %d %s, want 201", status, answer)
	}
	refusal := func(status int, answer string) (string, map[string]any) {
		t.Helper()
		var out struct {
			Code   string         `json:"code"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal([]byte(answer), &out); err != nil || status != http.StatusBadRequest {
			t.Fatalf("= %d %s, want 400", status, answer)
		}
		return out.Code, out.Params
	}
	// Two replicas of tp 2 need four of the three pinned cards: GWKS-572.
	if code, _ := refusal(createOnTwoCards(t, h, body("spare-two", `{"gpus":[0,1,2],"tp":2}`, `,"replicas":2`))); code != messages.ErrorPinnedGPUsTooFew {
		t.Fatalf("two replicas over three pins: code %s, want %s", code, messages.ErrorPinnedGPUsTooFew)
	}
	// One replica of tp 4 needs more than the two pinned cards.
	code, params := refusal(createOnTwoCards(t, h, body("short", `{"gpus":[0,1],"tp":4}`, "")))
	if code != ErrorPlacementParallelCardsMismatch || params["field"] != "placement.tp" || params["required"] != float64(4) || params["gpus"] != float64(2) {
		t.Fatalf("two pins, tp 4: %s %v, want %s on placement.tp", code, params, ErrorPlacementParallelCardsMismatch)
	}
}
