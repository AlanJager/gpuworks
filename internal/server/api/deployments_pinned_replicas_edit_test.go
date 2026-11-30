package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-572 through an edit: the replicas, the pinned cards and their
// parallelism are one form, and the edited result is held to the rule a
// create is. Raising the replicas past the pinned cards, or cutting the
// cards below what the replicas need, is refused with the figures and
// stores nothing; a deployment already past its cards may still come down.
func TestEditRefusesMoreReplicasThanThePinnedCardsHold(t *testing.T) {
	h, st, modelID := twoCardFixture(t)
	status, body := createOnTwoCards(t, h, pinnedReplicasBody(modelID, `,"replicas":2`))
	if status != http.StatusCreated {
		t.Fatalf("create = %d %s", status, body)
	}
	var created struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}
	id := created.ID
	stored := func() *store.Deployment {
		t.Helper()
		row, err := st.GetDeployment(id)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}

	status, body = putEdit(t, h, id, editBody(t, h, id, `"replicas":2`, `"replicas":3`), false)
	if status != http.StatusBadRequest {
		t.Fatalf("edit to 3 replicas = %d %s", status, body)
	}
	wantJSON(t, body, `{"code":"PINNED_GPUS_TOO_FEW","error":"the pinned GPUs hold fewer replicas than requested","params":{"gpus":[0,1],"maximum":2,"per_replica":1,"replicas":3}}`)

	status, body = putEdit(t, h, id, editBody(t, h, id, `"placement":{"gpus":[0,1],"tp":1}`, `"placement":{"gpus":[0],"tp":1}`), false)
	if status != http.StatusBadRequest {
		t.Fatalf("edit to one card = %d %s", status, body)
	}
	wantJSON(t, body, `{"code":"PINNED_GPUS_TOO_FEW","error":"the pinned GPUs hold fewer replicas than requested","params":{"gpus":[0],"maximum":1,"per_replica":1,"replicas":2}}`)
	if row := stored(); row.Replicas != 2 || row.Placement != `{"gpus":[0,1],"tp":1}` {
		t.Fatalf("a refused edit stored %d replicas on %s", row.Replicas, row.Placement)
	}

	// A deployment stored past its cards before the rule (four replicas on
	// two cards) comes down to three, still past them, without being refused.
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", id).Update("replicas", 4).Error; err != nil {
		t.Fatal(err)
	}
	status, body = putEdit(t, h, id, editBody(t, h, id, `"replicas":4`, `"replicas":3`), false)
	if status != http.StatusOK {
		t.Fatalf("scale-down edit = %d %s", status, body)
	}
	if row := stored(); row.Replicas != 3 {
		t.Fatalf("replicas after the scale-down edit = %d, want 3", row.Replicas)
	}
}
