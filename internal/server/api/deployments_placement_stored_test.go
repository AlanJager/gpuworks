package api

import (
	"encoding/json"
	"fmt"
	"net/http"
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
			if status, answer := putEdit(t, h, id, body, false); status != http.StatusOK {
				t.Fatalf("the draft sent back = %d %s", status, answer)
			}
			after, err := st.GetDeployment(id)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(after.Placement, "mode") || strings.Contains(after.Placement, `"1"`) {
				t.Fatalf("stored placement after the edit = %s, want only what the draft states", after.Placement)
			}
		})
	}
}
