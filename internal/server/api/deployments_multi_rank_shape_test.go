package api

import (
	"fmt"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/planning"
)

func TestMultiNodeRequestChecksReplicaRanksBeforeCreate(t *testing.T) {
	r := newAutoRig(t, 2)
	body := func(name, unitFields string) string {
		return fmt.Sprintf(`{"name":%q,"served_name":%q,"model_id":%d,"engine":"vllm","image":"vllm/vllm-openai:v0.25.1","quick_params":{"max_model_len":4096},"nnodes":2,"node_uuids":["au-1","au-2"],"placement":{"tp":2,"gpus":[]%s}}`, name, name, r.modelID, unitFields)
	}

	invalid := body("flat-ranks", `,"units":[{"node_uuid":"au-1","gpus":[0]},{"node_uuid":"au-2","gpus":[1]}]`)
	const field = "placement.units[0].followers"
	status, raw, preview := autoEvaluate(t, r, invalid)
	errs := fieldErrorsOf(t, raw)
	if status != http.StatusOK || preview.OK || len(errs) != 1 || errs[0].Code != ErrorReplicaUnitRanks || errs[0].Field != field {
		t.Errorf("invalid preview = %d ok=%v errors=%+v", status, preview.OK, errs)
	}
	rec, _ := r.create(t, invalid)
	refusal := decodeRefusal(t, rec.Body.String())
	if rec.Code != http.StatusBadRequest || refusal.Code != ErrorReplicaUnitRanks || refusal.Params["field"] != field || refusal.Params["ranks"] != float64(1) || refusal.Params["want"] != float64(2) {
		t.Errorf("invalid create = %d %s", rec.Code, rec.Body)
	}
	if count := r.deployments(t); count != 0 {
		t.Errorf("invalid request created %d deployments", count)
	}

	for _, tc := range []struct{ name, units string }{
		{"node-list", ""},
		{"leader-with-follower", `,"units":[{"node_uuid":"au-1","gpus":[0],"followers":[{"node_uuid":"au-2","gpus":[1]}]}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			valid := body(tc.name, tc.units)
			status, raw, preview := autoEvaluate(t, r, valid)
			if status != http.StatusOK || !preview.OK {
				t.Fatalf("valid preview = %d ok=%v errors=%+v", status, preview.OK, fieldErrorsOf(t, raw))
			}
			out := r.mustCreate(t, valid)
			dep := r.storedDeployment(t, out.ID)
			units := planning.ReplicaUnitsOf(dep, []string{"au-1", "au-2"})
			if len(units) != 1 || units[0].NodeUUID != "au-1" || len(units[0].Followers) != 1 || units[0].Followers[0].NodeUUID != "au-2" {
				t.Fatalf("stored replica topology = %+v", units)
			}
		})
	}
}
