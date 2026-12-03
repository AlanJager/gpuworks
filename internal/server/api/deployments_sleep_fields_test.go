package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestSleepFieldsInQuickParamsNameTheirRequestFields(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	modelID := automaticPlacementModel(t, st)
	dep := editableDeployment(t, h, modelID)
	draft, _ := getDraft(t, h, dep.ID)
	for _, tc := range []struct {
		key, use string
		value    any
	}{
		{key: "sleepable", use: "sleepable", value: true},
		{key: "env_unset", use: "container_overrides.env_unset", value: []string{"HF_HUB_OFFLINE"}},
	} {
		t.Run(tc.key, func(t *testing.T) {
			field := "quick_params." + tc.key
			quick, err := json.Marshal(map[string]any{tc.key: tc.value})
			if err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"name":"misplaced-sleep","served_name":"misplaced-sleep","model_id":%d,"engine":"vllm","image":"example/vllm:test","node_uuid":"auto-big","quick_params":%s}`, modelID, quick)
			t.Run("create", func(t *testing.T) {
				rec := httptest.NewRecorder()
				h.createDeployment(rec, httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body)))
				refusal := decodeRefusal(t, rec.Body.String())
				if rec.Code != http.StatusBadRequest || refusal.Code != ErrorRequestFieldMisplaced || refusal.Params["field"] != field || refusal.Params["use"] != tc.use {
					t.Fatalf("create = %d %s, want %s on %s using %s", rec.Code, rec.Body, ErrorRequestFieldMisplaced, field, tc.use)
				}
			})
			t.Run("evaluate", func(t *testing.T) {
				status, preview := evaluateForFieldErrors(t, h, body)
				errors := fieldErrorsOf(t, preview)
				if status != http.StatusOK || string(preview["ok"]) != "false" || len(errors) != 1 ||
					errors[0].Field != field || errors[0].Code != ErrorRequestFieldMisplaced || errors[0].Params["use"] != tc.use {
					t.Fatalf("evaluate = %d ok=%s errors=%+v", status, preview["ok"], errors)
				}
			})
			t.Run("edit", func(t *testing.T) {
				edit := draft.Deployment
				edit.QuickParams = cloneAnyMap(edit.QuickParams)
				edit.QuickParams[tc.key] = tc.value
				for _, dryRun := range []bool{true, false} {
					status, body := putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision}, dryRun)
					refusal := decodeRefusal(t, body)
					if status != http.StatusBadRequest || refusal.Code != ErrorRequestFieldMisplaced || refusal.Params["field"] != field || refusal.Params["use"] != tc.use {
						t.Fatalf("edit dry_run=%v = %d %s, want %s on %s using %s", dryRun, status, body, ErrorRequestFieldMisplaced, field, tc.use)
					}
				}
			})
		})
	}
	after, _ := getDraft(t, h, dep.ID)
	if after.Revision != draft.Revision {
		t.Fatal("a refused edit changed the deployment")
	}
}

func TestEditYieldPolicyPointsToDedicatedRoute(t *testing.T) {
	h, st := automaticPlacementFixture(t)
	dep := editableDeployment(t, h, automaticPlacementModel(t, st))
	draft, _ := getDraft(t, h, dep.ID)
	edit := draft.Deployment
	edit.YieldPolicy = &dto.YieldPolicyRequest{Policy: "anytime"}
	const use = "PUT /api/v1/deployments/{id}/yield-policy"
	for _, dryRun := range []bool{true, false} {
		status, body := putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: edit, BaseRevision: draft.Revision}, dryRun)
		refusal := decodeRefusal(t, body)
		if status != http.StatusBadRequest || refusal.Code != ErrorRequestFieldMisplaced || refusal.Params["field"] != "deployment.yield_policy" || refusal.Params["use"] != use {
			t.Errorf("edit dry_run=%v = %d %s, want %s on deployment.yield_policy", dryRun, status, body, ErrorRequestFieldMisplaced)
		}
	}
	previewRequest, err := json.Marshal(dto.EvaluateRequest{DeployRequest: edit, DeploymentID: dep.ID})
	if err != nil {
		t.Fatal(err)
	}
	status, preview := evaluateForFieldErrors(t, h, string(previewRequest))
	errors := fieldErrorsOf(t, preview)
	if status != http.StatusOK || string(preview["ok"]) != "false" || len(errors) != 1 ||
		errors[0].Field != "yield_policy" || errors[0].Code != ErrorRequestFieldMisplaced || errors[0].Params["use"] != use {
		t.Errorf("edit preview = %d ok=%s errors=%+v", status, preview["ok"], errors)
	}
	after, _ := getDraft(t, h, dep.ID)
	if after.Revision != draft.Revision {
		t.Fatal("a refused yield policy edit changed the deployment")
	}
}

func TestEditPDDeploymentCanClearStoredPriorityScheduling(t *testing.T) {
	h, modelID, st := pdAPIFixture(t)
	create := httptest.NewRecorder()
	h.createDeployment(create, httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(pdBody(modelID, pdOneEach, ""))))
	var dep dto.Deployment
	if err := json.Unmarshal(create.Body.Bytes(), &dep); create.Code != http.StatusCreated || err != nil {
		t.Fatalf("create PD = %d %s, decode=%v", create.Code, create.Body, err)
	}
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("priority_scheduling", true).Error; err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, dep.ID)
	off := false
	draft.Deployment.PriorityScheduling = &off
	status, body := putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision, Apply: "none"}, false)
	if status != http.StatusOK || decodeEditResult(t, body).Deployment.PriorityScheduling {
		t.Fatalf("clearing legacy PD priority = %d %s", status, body)
	}
	row, err := st.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.PriorityScheduling {
		t.Fatal("the edit kept the legacy PD priority setting")
	}
}
