package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// Strict reading is for requests only: a row an older server stored with
// keys and values a request may no longer state (an older form's mode and
// node_uuid, a degree of 0, a degree as text) still reads, its draft states
// what the placement means and nothing else, and that draft sent back is an
// edit the server takes (GWKS-596).
func TestAStoredPlacementARequestMayNoLongerStateStillReadsAndEdits(t *testing.T) {
	for _, tc := range []struct {
		name, stored, draft string
	}{
		{"older form keys and a zero degree", `{"mode":"manual","node_uuid":"npu-node","tp":0,"gpus":[0]}`, `"placement":{"gpus":[0]}`},
		{"a degree as text", `{"tp":"1","pp":1}`, `"placement":{"pp":1}`},
		// The shape QA sent before the placement was typed (GWKS-589).
		{"a key the document does not take", `{"gpus":[0],"tp":1,"nnodes":1}`, `"placement":{"gpus":[0],"tp":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, st, id := ascendSleepingFixture(t, "stored_"+strings.ReplaceAll(tc.name, " ", "_"))
			if err := st.DB().Model(&store.Deployment{}).Where("id = ?", id).Update("placement", tc.stored).Error; err != nil {
				t.Fatal(err)
			}
			_, raw := getDraft(t, h, id)
			if !strings.Contains(raw, tc.draft) {
				t.Fatalf("draft lacks %s\n%s", tc.draft, raw)
			}
			var wire struct {
				Deployment json.RawMessage `json:"deployment"`
				Revision   string          `json:"revision"`
			}
			if err := json.Unmarshal([]byte(raw), &wire); err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"deployment":%s,"base_revision":%q,"apply":"none"}`, wire.Deployment, wire.Revision)
			// The draft sent back unchanged is no change: what the stored
			// placement means is compared, not the column's text.
			status, answer := putEdit(t, h, id, body, true)
			if status != http.StatusOK {
				t.Fatalf("dry run of the draft sent back = %d %s", status, answer)
			}
			if plan := decodePlan(t, answer); len(plan.Changes) != 0 || plan.Restart {
				t.Fatalf("an unchanged draft planned %s", answer)
			}
			if status, answer := putEdit(t, h, id, body, false); status != http.StatusOK {
				t.Fatalf("the draft sent back = %d %s", status, answer)
			}
			if slices.Contains(deploymentEventCodes(t, st, id), store.EventDeploymentEdited) {
				t.Fatal("an edit that changed nothing was recorded")
			}
			after, err := st.GetDeployment(id)
			if err != nil {
				t.Fatal(err)
			}
			if after.Placement != tc.stored {
				t.Fatalf("stored placement after an edit that changed nothing = %s, want %s kept", after.Placement, tc.stored)
			}
			// A real edit of the placement stores what the draft states.
			edited := map[string]json.RawMessage{}
			if err := json.Unmarshal(wire.Deployment, &edited); err != nil {
				t.Fatal(err)
			}
			_, raw = getDraft(t, h, id)
			if err := json.Unmarshal([]byte(raw), &wire); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(wire.Deployment, &edited); err != nil {
				t.Fatal(err)
			}
			edited["placement"] = json.RawMessage(`{"gpus":[0],"tp":1,"pp":1}`)
			encoded, _ := json.Marshal(map[string]any{"deployment": edited, "base_revision": wire.Revision, "apply": "none"})
			if status, answer := putEdit(t, h, id, string(encoded), false); status != http.StatusOK {
				t.Fatalf("edit of the placement = %d %s", status, answer)
			}
			if after, _ = st.GetDeployment(id); !sameJSON(after.Placement, `{"gpus":[0],"tp":1,"pp":1}`) {
				t.Fatalf("stored placement after an edit = %s, want what the edit states", after.Placement)
			}
		})
	}
}
