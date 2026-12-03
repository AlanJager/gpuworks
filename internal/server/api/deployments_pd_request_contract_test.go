package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestPDTemplateRequestReportsTheRejectedField(t *testing.T) {
	h, modelID, st := pdAPIFixture(t)
	if err := st.ReconcileInferenceCatalog([]store.InferenceModel{{
		ModelID: "org/pd", Source: "upstream", Specs: []store.InferenceSpecRow{{
			Name: "pd-only", Scenario: "balanced", Quantization: "bf16", Engine: "vllm",
			Image: "vllm/vllm-openai:v0.25.1", PDMode: "vllm-nixl", WeightBytes: 1 << 30,
			WeightSources: `[{"provider":"huggingface","repo_id":"org/pd"}]`, GPUs: `{"vendor":"nvidia"}`,
		}},
	}}); err != nil {
		t.Fatal(err)
	}
	template, err := st.InferenceModelByModelID("org/pd")
	if err != nil {
		t.Fatal(err)
	}
	extra := fmt.Sprintf(`,"template_id":%d,"template_spec_source":"upstream","template_spec_name":"pd-only"`, template.ID)
	const cardField = "placement.pd.roles.prefill.units[0].gpus[0]"
	for _, tt := range []struct {
		name, pd, code, field, param, value string
	}{
		{"missing PD", "null", messages.ErrorPDSpecModeMismatch, "placement.pd.mode", "mode", "vllm-nixl"},
		{"bad card retains the requested mode", strings.Replace(pdOneEach, `"gpus":[0]`, `"gpus":[-1]`, 1),
			messages.ErrorPlacementNumberInvalid, cardField, "field", cardField},
		{"fallback explains the choices", strings.TrimSuffix(pdOneEach, "}") + `,"fallback":"off"}`,
			messages.ErrorPDFallbackInvalid, "placement.pd.fallback", "allowed", "decode, fail"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := pdBody(modelID, tt.pd, extra)
			rec := httptest.NewRecorder()
			h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
			var result dto.EvaluateResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusOK || result.OK || len(result.Errors) != 1 {
				t.Fatalf("evaluate responded with HTTP %d, ok=%t, errors=%+v", rec.Code, result.OK, result.Errors)
			}
			got := result.Errors[0]
			if got.Code != tt.code || got.Field != tt.field || got.Params[tt.param] != tt.value {
				t.Fatalf("evaluate error = %+v", got)
			}
			rec = httptest.NewRecorder()
			h.createDeployment(rec, httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body)))
			var refusal struct {
				Code   string         `json:"code"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &refusal); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusBadRequest || refusal.Code != tt.code || refusal.Params[tt.param] != tt.value {
				t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
			}
		})
	}
	if deployments, err := st.ListDeployments(); err != nil || len(deployments) != 0 {
		t.Fatalf("refused requests left deployments: %v, %v", deployments, err)
	}
	body := pdBody(modelID, pdOneEach, extra)
	rec := httptest.NewRecorder()
	h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(body)))
	var evaluated dto.EvaluateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &evaluated); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || !evaluated.OK || evaluated.PD == nil || evaluated.PD.Mode != "vllm-nixl" {
		t.Fatalf("valid PD evaluate = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.createDeployment(rec, httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body)))
	var created dto.Deployment
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusCreated || created.PD == nil || created.PD.Mode != "vllm-nixl" {
		t.Fatalf("valid PD create = %d %s", rec.Code, rec.Body.String())
	}
}
