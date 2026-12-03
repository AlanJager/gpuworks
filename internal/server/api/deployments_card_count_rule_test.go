package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-488: a template whose placement rule takes a fixed number of cards per
// node ("this recipe requires exactly 4 GPUs per node"), asked for another
// number. The create used to answer DEPLOYMENT_NEVER_FITS, "no node could fit
// a replica even with nothing else on it", with the rule's prose buried in
// reason_params: read as a capacity shortage, with no field to fix. It now
// answers PLACEMENT_GPU_COUNT_REJECTED on the field that states the count,
// with the count asked for and the counts the rule takes that the node has
// the cards for, or PLACEMENT_GPU_COUNT_EXCEEDS_NODE when the rule takes only
// more cards than the node has; the evaluation puts the same code on that
// field. A rule that refuses the cards themselves (too
// little memory), whatever their number, is still a never-fits.
func TestARuleThatTakesAFixedCardCountRefusesAnotherCountOnItsField(t *testing.T) {
	st, err := store.Open("file:card_count_rule?mode=memory&cache=shared", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.RegisterNode("four-cards", store.HashToken("token"), "four-cards"); err != nil {
		t.Fatal(err)
	}
	gpus := make([]proto.GPUInfo, 4)
	for i := range gpus {
		gpus[i] = proto.GPUInfo{Index: i, Name: "NVIDIA L40S", Vendor: "nvidia", ArchID: "sm_89", ComputeCapability: "8.9", MemoryTotalBytes: 48 << 30, Healthy: true}
	}
	if err := st.UpdateNodeStatus("four-cards", proto.NodeStatus{
		Sys:  proto.SysInfo{Hostname: "four-cards", Arch: "amd64", GPUVendor: "nvidia", Framework: "cuda", FrameworkVersion: "13.0"},
		GPUs: gpus,
	}); err != nil {
		t.Fatal(err)
	}
	deploy.SetDefaultImage("vllm", "example/vllm:test")
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "acme/fixed-count", Name: "fixed-count", WeightBytes: 8 << 30})
	if err != nil {
		t.Fatal(err)
	}
	rule := func(body string) string {
		raw, err := json.Marshal(map[string]string{"language": "starlark", "resolver": "def resolve(gpu):\n" + body + "    return accept(gpu_memory_mib_per_device=16384)\n"})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	spec := func(name, placement string) store.InferenceSpecRow {
		return store.InferenceSpecRow{
			Name: name, Scenario: "balanced", Engine: "vllm", Image: "example/vllm:test", Quantization: "bf16",
			WeightBytes: 8 << 30, Placement: placement,
			WeightSources: `[{"provider":"huggingface","repo_id":"acme/fixed-count"}]`,
			GPUs:          `{"vendor":"nvidia","cc":">=8.0"}`,
		}
	}
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{{
		ModelID: "acme/fixed-count", DisplayTitle: "Fixed count", Source: "upstream", Architecture: "llama", ContextLength: 8192,
		Specs: []store.InferenceSpecRow{
			spec("exactly-four", rule("    if gpu.count != 4: return reject(\"this recipe requires exactly 4 GPUs per node\")\n")),
			spec("exactly-eight", rule("    if gpu.count != 8: return reject(\"this recipe requires exactly 8 GPUs per node\")\n")),
			spec("four-or-eight", rule("    if gpu.count != 4 and gpu.count != 8: return reject(\"this recipe runs on 4 or 8 GPUs per node\")\n")),
			spec("big-cards", rule("    if gpu.min_memory_gib < 80: return reject(\"the weights and a minimal KV pool need 80 GiB; these cards offer less\")\n")),
		},
	}}); err != nil {
		t.Fatal(err)
	}
	template, err := st.InferenceModelByModelID("acme/fixed-count")
	if err != nil {
		t.Fatal(err)
	}
	h := &apiHandlers{d: Deps{Store: st}}
	request := func(name, specName, placementMode, placement string) string {
		node := `"node_uuid":"four-cards",`
		if placementMode == "auto" {
			node = ""
		}
		return fmt.Sprintf(`{"name":%q,"model_id":%d,"template_id":%d,"template_spec_source":"upstream","template_spec_name":%q,"engine":"vllm","image":"example/vllm:test",%s"placement_mode":%q,"placement":%s,"quick_params":{}}`,
			name, model.ID, template.ID, specName, node, placementMode, placement)
	}
	type refusal struct {
		Code   string         `json:"code"`
		Params map[string]any `json:"params"`
	}
	create := func(body string) (int, refusal, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.createDeployment(rec, httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body)))
		var got refusal
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		return rec.Code, got, rec.Body.String()
	}
	for _, test := range []struct {
		name, spec, mode, placement string
		code, field                 string
		requested                   float64
		accepted                    []any
	}{
		{name: "tp two of exactly four", spec: "exactly-four", mode: "manual", placement: `{"tp":2}`, code: messages.ErrorPlacementGPUCountRejected, field: "placement.tp", requested: 2, accepted: []any{4.0}},
		{name: "one pinned card of exactly four", spec: "exactly-four", mode: "manual", placement: `{"gpus":[0]}`, code: messages.ErrorPlacementGPUCountRejected, field: "placement.gpus", requested: 1, accepted: []any{4.0}},
		// Eight is a count the rule takes, but not one a four-card node can
		// be set to: only four is offered.
		{name: "tp two of four or eight", spec: "four-or-eight", mode: "manual", placement: `{"tp":2}`, code: messages.ErrorPlacementGPUCountRejected, field: "placement.tp", requested: 2, accepted: []any{4.0}},
		{name: "automatic, tp two of exactly four", spec: "exactly-four", mode: "auto", placement: `{"tp":2}`, code: messages.ErrorPlacementGPUCountRejected, field: "placement.tp", requested: 2, accepted: []any{4.0}},
		{name: "tp four of exactly eight on four cards", spec: "exactly-eight", mode: "manual", placement: `{"tp":4}`, code: messages.ErrorPlacementGPUCountExceedsNode, field: "placement.tp", requested: 4, accepted: []any{8.0}},
	} {
		t.Run(test.name, func(t *testing.T) {
			status, got, body := create(request("count-"+strings.ReplaceAll(test.name, " ", "-"), test.spec, test.mode, test.placement))
			if status != http.StatusBadRequest || got.Code != test.code {
				t.Fatalf("create = %d %s, want 400 %s", status, body, test.code)
			}
			if got.Params["field"] != test.field || got.Params["requested"] != test.requested || fmt.Sprint(got.Params["accepted"]) != fmt.Sprint(test.accepted) || got.Params["node"] != "four-cards" || got.Params["node_gpus"] != 4.0 || got.Params["detail"] == "" {
				t.Fatalf("params = %#v, want field %s, requested %v, accepted %v, the node, its four cards and the rule's words", got.Params, test.field, test.requested, test.accepted)
			}
			rec := httptest.NewRecorder()
			h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/deployments/evaluate", strings.NewReader(request("evaluate", test.spec, test.mode, test.placement))))
			var evaluated struct {
				OK     bool `json:"ok"`
				Errors []struct {
					Field  string         `json:"field"`
					Code   string         `json:"code"`
					Params map[string]any `json:"params"`
				} `json:"errors"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &evaluated); err != nil || rec.Code != http.StatusOK || evaluated.OK || len(evaluated.Errors) != 1 {
				t.Fatalf("evaluate = %d %s, want ok false with one field error", rec.Code, rec.Body)
			}
			if e := evaluated.Errors[0]; e.Field != test.field || e.Code != test.code || fmt.Sprint(e.Params["accepted"]) != fmt.Sprint(test.accepted) {
				t.Fatalf("evaluate error = %+v, want %s on %s", e, test.code, test.field)
			}
		})
	}
	// The count the rule takes is created; cards the rule refuses whatever
	// their number are a never-fits, as before.
	if status, _, body := create(request("count-four", "exactly-four", "manual", `{"tp":4}`)); status != http.StatusCreated {
		t.Fatalf("tp four of exactly four = %d %s", status, body)
	}
	if status, got, body := create(request("count-big-cards", "big-cards", "manual", `{"tp":2}`)); status != http.StatusBadRequest || got.Code != ErrorDeploymentNeverFits {
		t.Fatalf("a memory rule = %d %s, want 400 %s", status, body, ErrorDeploymentNeverFits)
	}
}
