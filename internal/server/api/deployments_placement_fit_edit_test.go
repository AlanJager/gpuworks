package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A two-node deployment stored before the rule on the pinned cards
// (GWKS-589's shape: two cards pinned on each node, tp 2) is judged by the
// edit preview as the edit judges it: an edit of another field neither
// shows PLACEMENT_PARALLEL_CARDS_MISMATCH in the preview nor is refused on
// save, while an edit that changes the placement is judged by the rule in
// both.
func TestTheEditPreviewJudgesThePinnedCardsAsTheEditDoes(t *testing.T) {
	r := newAutoRig(t, 2)
	created := r.mustCreate(t, fmt.Sprintf(`{"name":"legacy-pins","served_name":"legacy-pins","model_id":%d,"engine":"vllm","image":"vllm/vllm-openai:v0.25.1","nnodes":2,"node_uuid":"au-1","node_uuids":["au-1","au-2"],"placement":{"gpus":[0,1],"tp":4,"pp":1},"placement_mode":"manual","quick_params":{"max_model_len":4096}}`, r.modelID))
	// The row as an older server stored it: every pinned card is not used.
	if err := r.st.DB().Model(&store.Deployment{}).Where("id = ?", created.ID).Update("placement", `{"gpus":[0,1],"pp":1,"tp":2,"units":[{"node_uuid":"au-1","followers":[{"node_uuid":"au-2"}]}]}`).Error; err != nil {
		t.Fatal(err)
	}
	rec := r.do(r.session, http.MethodGet, fmt.Sprintf("/api/v1/deployments/%d/draft", created.ID), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("draft = %d %s", rec.Code, rec.Body)
	}
	var draft dto.DeploymentDraft
	if err := json.Unmarshal(rec.Body.Bytes(), &draft); err != nil {
		t.Fatal(err)
	}
	mismatch := func(req dto.DeployRequest) bool {
		t.Helper()
		raw, _ := json.Marshal(dto.EvaluateRequest{DeployRequest: req, DeploymentID: created.ID})
		rec := r.do(r.session, http.MethodPost, "/api/v1/evaluate", string(raw))
		if rec.Code != http.StatusOK {
			t.Fatalf("evaluate = %d %s", rec.Code, rec.Body)
		}
		var resp dto.EvaluateResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		for _, item := range resp.Errors {
			if item.Code == ErrorPlacementParallelCardsMismatch {
				return true
			}
		}
		return false
	}
	other := draft.Deployment
	other.StartTimeoutSec = 900
	if mismatch(other) {
		t.Fatal("the edit preview of another field showed the pinned-card refusal the save does not make")
	}
	edit, _ := json.Marshal(map[string]any{"deployment": other, "base_revision": draft.Revision, "apply": "none"})
	if rec := r.do(r.session, http.MethodPut, fmt.Sprintf("/api/v1/deployments/%d", created.ID), string(edit)); rec.Code != http.StatusOK {
		t.Fatalf("edit of start_timeout_sec = %d %s", rec.Code, rec.Body)
	}
	// Changing the placement is judged: the preview and the save agree.
	changed := draft.Deployment
	changed.Placement = changed.Placement.Clone()
	one := 1
	changed.Placement.TP = &one
	if !mismatch(changed) {
		t.Fatal("the edit preview of a changed placement did not judge the pinned cards")
	}
}
