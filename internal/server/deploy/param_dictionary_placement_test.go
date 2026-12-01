package deploy

import (
	"errors"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The degrees are the placement's: a request that states them in
// quick_params is told where they go (GWKS-596), while a stored row that
// an older server kept them in still normalizes, the key dropped.
func TestPlacementOwnedQuickParamsAreRefusedOnRequestsOnly(t *testing.T) {
	for key, use := range map[string]string{"tensor_parallel_size": "placement.tp", "pipeline_parallel_size": "placement.pp"} {
		_, err := Materialize(MaterializeInput{Engine: EngineVLLM, Raw: map[string]any{"max_model_len": 4096, key: 2}})
		var product *messages.ProductError
		if !errors.As(err, &product) || product.Code() != messages.ErrorRequestFieldMisplaced ||
			product.Params()["field"] != "quick_params."+key || product.Params()["use"] != use {
			t.Fatalf("%s: err = %v, want %s naming quick_params.%s and %s", key, err, messages.ErrorRequestFieldMisplaced, key, use)
		}
		out, _, err := NormalizeStoredLaunchConfig(StoredLaunchConfig{Engine: EngineVLLM, QuickParamsJSON: `{"max_model_len":4096,"` + key + `":2}`})
		if err != nil {
			t.Fatalf("%s: a stored row was refused: %v", key, err)
		}
		if out.QuickParamsJSON == "" || containsKey(out.QuickParamsJSON, key) {
			t.Fatalf("%s: stored quick_params = %s, want the key dropped", key, out.QuickParamsJSON)
		}
	}
	if _, err := Materialize(MaterializeInput{Engine: EngineVLLM, Raw: map[string]any{"data_parallel_size": 2}}); err != nil {
		t.Fatalf("data_parallel_size is a dictionary row of its own: %v", err)
	}
}

func containsKey(document, key string) bool {
	return strings.Contains(document, `"`+key+`"`)
}
