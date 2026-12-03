package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestLegacyPDFieldsAreRejectedByCreateAndEvaluate(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	base := fmt.Sprintf(`{"name":"legacy-pd","model_id":%d,"engine":"vllm","image":"example/vllm:test","node_uuid":"auto-big"`, modelID)
	for _, tc := range []struct{ field, value string }{
		{"node_selection_mode", `"pd"`},
		{"pd_mode", `"vllm-nixl"`},
		{"pd_fallback", `"fail"`},
		{"pd_roles", `{"prefill":{"tp":1,"units":[]},"decode":{"tp":1,"units":[]}}`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			body := base + fmt.Sprintf(`,%q:%s}`, tc.field, tc.value)
			for route, handler := range map[string]http.HandlerFunc{
				"/api/v1/evaluate":    h.evaluate,
				"/api/v1/deployments": h.createDeployment,
			} {
				rec := httptest.NewRecorder()
				handler(rec, httptest.NewRequest(http.MethodPost, route, strings.NewReader(body)))
				var result struct {
					Code   string         `json:"code"`
					Params map[string]any `json:"params"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if rec.Code != http.StatusBadRequest || result.Code != ErrorRequestFieldUnknown || result.Params["field"] != tc.field {
					t.Fatalf("%s = %d %s", route, rec.Code, rec.Body.String())
				}
			}
		})
	}
	if rows, err := st.ListDeployments(); err != nil || len(rows) != 0 {
		t.Fatalf("legacy PD request created %d deployments, error %v", len(rows), err)
	}
}

func TestEditPDDeploymentTurnsOffLegacyPriority(t *testing.T) {
	h, modelID, st := pdAPIFixture(t)
	rec := httptest.NewRecorder()
	h.createDeployment(rec, httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(pdBody(modelID, pdOneEach, ""))))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", created.ID).Update("priority_scheduling", true).Error; err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, created.ID)
	off := false
	draft.Deployment.PriorityScheduling = &off
	status, answer := putEdit(t, h, created.ID, map[string]any{"deployment": draft.Deployment, "base_revision": draft.Revision, "apply": "all"}, false)
	if status != http.StatusOK {
		t.Fatalf("edit = %d %s", status, answer)
	}
	dep, err := st.GetDeployment(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dep.PriorityScheduling {
		t.Fatal("priority remained enabled after the edit turned it off")
	}
}
