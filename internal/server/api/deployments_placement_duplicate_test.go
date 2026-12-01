package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// A create that pins a card twice is refused with the card and the path of
// the second statement, before anything is placed (verify on 122 after #281:
// {"gpus":[0,0],"tp":4} on two nodes waited as no_free_gpu, and
// {"gpus":[1,1],"tp":2} on one node as insufficient_empty_gpus). The
// evaluation answers it on the same field.
func TestCreateRefusesACardPinnedTwice(t *testing.T) {
	for _, tc := range []struct {
		name, shape, placement, field string
		gpu                           float64
	}{
		{"two nodes", `"nnodes":2,"node_uuid":"au-1","node_uuids":["au-1","au-2"]`, `{"gpus":[0,0],"tp":4}`, "placement.gpus[1]", 0},
		{"one node", `"node_uuid":"au-1"`, `{"gpus":[1,1],"tp":2}`, "placement.gpus[1]", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAutoRig(t, 2)
			body := fmt.Sprintf(`{"name":"dup","served_name":"dup","model_id":%d,"engine":"vllm","image":"vllm/vllm-openai:v0.25.1",%s,"placement":%s,"placement_mode":"manual","quick_params":{"max_model_len":4096}}`, r.modelID, tc.shape, tc.placement)
			rec := r.do(r.session, http.MethodPost, "/api/v1/deployments", body)
			var refusal struct {
				Code   string         `json:"code"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &refusal); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusBadRequest || refusal.Code != ErrorPlacementGPUDuplicate || refusal.Params["field"] != tc.field || refusal.Params["gpu"] != tc.gpu {
				t.Fatalf("create = %d %s, want 400 %s on %s", rec.Code, rec.Body, ErrorPlacementGPUDuplicate, tc.field)
			}
			if deps, _ := r.st.ListDeployments(); len(deps) != 0 {
				t.Fatalf("a refused create stored %d deployment(s)", len(deps))
			}
			status, _, resp := autoEvaluate(t, r, body)
			if status != http.StatusOK || resp.OK {
				t.Fatalf("evaluate = %d ok %v", status, resp.OK)
			}
			found := false
			for _, item := range resp.Errors {
				found = found || (item.Code == ErrorPlacementGPUDuplicate && item.Field == tc.field)
			}
			if !found {
				t.Fatalf("evaluate errors = %+v, want %s on %s", resp.Errors, ErrorPlacementGPUDuplicate, tc.field)
			}
		})
	}
}
