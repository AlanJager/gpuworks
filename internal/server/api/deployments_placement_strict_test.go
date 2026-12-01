package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// GWKS-582 / GWKS-589: a create's placement is read as it was written, or
// refused with the field it names. Before, a value the reader could not use
// was taken as unset and replaced (tp 0 ran as 1), a degree that did not fit
// the pinned cards ran on a subset of them (two cards pinned on each of two
// nodes ran tp 2 on one card each), and keys the request does not declare
// were kept or dropped silently (placement.nnodes, quick_params.tensor_parallel_size).
func TestCreateRefusesAPlacementItCannotRunAsWritten(t *testing.T) {
	for _, tc := range []struct {
		name, placement, quick, field string
		nodes                         int
	}{
		{name: "tp zero", placement: `{"tp":0,"gpus":[0]}`, field: "placement.tp", nodes: 1},
		{name: "tp negative", placement: `{"tp":-2}`, field: "placement.tp", nodes: 1},
		{name: "tp not whole", placement: `{"tp":1.5}`, field: "placement.tp", nodes: 1},
		{name: "tp as text", placement: `{"tp":"2"}`, field: "placement.tp", nodes: 1},
		{name: "pp zero", placement: `{"tp":1,"pp":0}`, field: "placement.pp", nodes: 1},
		{name: "single node: tp needs more cards than pinned", placement: `{"gpus":[0],"tp":2}`, field: "placement.tp", nodes: 1},
		{name: "two nodes: pinned cards left unused", placement: `{"gpus":[0,1],"tp":2,"pp":1}`, field: "placement.tp", nodes: 2},
		{name: "two nodes: tp needs more cards than pinned", placement: `{"gpus":[0],"tp":4}`, field: "placement.tp", nodes: 2},
		{name: "unknown placement key", placement: `{"gpus":[0],"nnodes":2}`, field: "placement.nnodes", nodes: 2},
		{name: "tp in the engine dictionary", placement: `{"tp":2}`, quick: `,"tensor_parallel_size":2`, field: "quick_params.tensor_parallel_size", nodes: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAutoRig(t, 2)
			shape := `"node_uuid":"au-1"`
			if tc.nodes == 2 {
				shape = `"nnodes":2,"node_uuid":"au-1","node_uuids":["au-1","au-2"]`
			}
			body := fmt.Sprintf(`{"name":"strict","served_name":"strict","model_id":%d,"engine":"vllm","image":"vllm/vllm-openai:v0.25.1",%s,"placement":%s,"placement_mode":"manual","quick_params":{"max_model_len":4096%s}}`, r.modelID, shape, tc.placement, tc.quick)
			rec := r.do(r.session, http.MethodPost, "/api/v1/deployments", body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("create = %d %s, want 400 naming %s", rec.Code, rec.Body.String(), tc.field)
			}
			var refused struct {
				Code   string         `json:"code"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &refused); err != nil {
				t.Fatal(err)
			}
			if refused.Params["field"] != tc.field {
				t.Fatalf("refusal = %s, want params.field %q", rec.Body.String(), tc.field)
			}
			if deps, _ := r.st.ListDeployments(); len(deps) != 0 {
				t.Fatalf("a refused create stored %d deployment(s)", len(deps))
			}
		})
	}
}

// The shapes that do fit stay accepted: pinned cards with no degree stated
// (the degree is derived from them), and a degree that uses every pinned card.
func TestCreateKeepsAPlacementThatFitsItsPinnedCards(t *testing.T) {
	for _, tc := range []struct{ name, placement string }{
		{name: "pinned, degree derived", placement: `{"gpus":[0,1]}`},
		{name: "tp over every pinned card", placement: `{"gpus":[0,1],"tp":4}`},
		{name: "tp and pp over every pinned card", placement: `{"gpus":[0,1],"tp":2,"pp":2}`},
		{name: "degree only", placement: `{"tp":2}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAutoRig(t, 2)
			body := fmt.Sprintf(`{"name":"fits","served_name":"fits","model_id":%d,"engine":"vllm","image":"vllm/vllm-openai:v0.25.1","nnodes":2,"node_uuid":"au-1","node_uuids":["au-1","au-2"],"placement":%s,"placement_mode":"manual","quick_params":{"max_model_len":4096}}`, r.modelID, tc.placement)
			r.mustCreate(t, body)
		})
	}
}
