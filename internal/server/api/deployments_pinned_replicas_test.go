package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// pinnedReplicasBody is a manual single-node request on twoCardFixture's
// node pinning both its cards, one card per replica, with the replica count
// shape states (empty for the form's default).
func pinnedReplicasBody(modelID uint, shape string) string {
	return fmt.Sprintf(`{"name":"pinned-replicas","model_id":%d,"engine":"vllm","node_uuid":"two-card","image":"example/vllm:test","placement":{"gpus":[0,1],"tp":1},"quick_params":{}%s}`, modelID, shape)
}

// GWKS-572: a deployment pinned to N whole cards that asks for more replicas
// than those cards hold at once is told so where it is asked - beside the
// replica count in the preview, as a refusal of the create - with the
// figures, instead of being created and then refused as pool_no_fit for
// ever. Within the cards' room, and at the form's default of one replica,
// nothing is refused.
func TestEvaluateAndCreateRefuseMoreReplicasThanThePinnedCardsHold(t *testing.T) {
	h, st, modelID := twoCardFixture(t)
	const wantParams = `{"gpus":"0, 1","maximum":2,"per_replica":1,"replicas":3}`

	rec := httptest.NewRecorder()
	h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(pinnedReplicasBody(modelID, `,"replicas":3`))))
	if rec.Code != http.StatusOK {
		t.Fatalf("evaluate = %d %s", rec.Code, rec.Body)
	}
	var evaluated map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &evaluated); err != nil {
		t.Fatal(err)
	}
	wantJSON(t, string(evaluated["ok"]), `false`)
	wantJSON(t, string(evaluated["errors"]), `[{"field":"replicas","code":"PINNED_GPUS_TOO_FEW","params":`+wantParams+`}]`)

	status, body := createOnTwoCards(t, h, pinnedReplicasBody(modelID, `,"replicas":3`))
	if status != http.StatusBadRequest {
		t.Fatalf("create = %d %s", status, body)
	}
	wantJSON(t, body, `{"code":"PINNED_GPUS_TOO_FEW","error":"the pinned GPUs hold fewer replicas than requested","params":`+wantParams+`}`)
	if rows, err := st.ListDeployments(); err != nil || len(rows) != 0 {
		t.Fatalf("a refused create stored %d deployments (%v)", len(rows), err)
	}

	for _, shape := range []string{``, `,"replicas":1`, `,"replicas":2`} {
		rec := httptest.NewRecorder()
		h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(pinnedReplicasBody(modelID, shape))))
		if strings.Contains(rec.Body.String(), "PINNED_GPUS_TOO_FEW") {
			t.Fatalf("evaluate%s refused replicas the pinned cards hold: %s", shape, rec.Body)
		}
	}
	// An automatic request's cards are the scheduler's, whatever it sends:
	// they bound nothing.
	rec = httptest.NewRecorder()
	h.evaluate(rec, httptest.NewRequest(http.MethodPost, "/api/v1/evaluate", strings.NewReader(strings.Replace(pinnedReplicasBody(modelID, `,"replicas":3`), `"node_uuid":"two-card"`, `"placement_mode":"auto"`, 1))))
	if strings.Contains(rec.Body.String(), "PINNED_GPUS_TOO_FEW") {
		t.Fatalf("an automatic draft was bounded by cards it does not pin: %s", rec.Body)
	}
}

// Scaling a deployment pinned to two cards to a third replica is refused
// with the same figures; scaling within them, or down, is not.
func TestScalingPastThePinnedCardsIsRefused(t *testing.T) {
	h, _, modelID := twoCardFixture(t)
	status, body := createOnTwoCards(t, h, pinnedReplicasBody(modelID, `,"replicas":1`))
	if status != http.StatusCreated {
		t.Fatalf("create = %d %s", status, body)
	}
	var created struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}
	scale := func(replicas int) (int, string) {
		rec := httptest.NewRecorder()
		h.scaleReplicas(rec, withID(httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/v1/deployments/%d/replicas", created.ID), strings.NewReader(fmt.Sprintf(`{"replicas":%d}`, replicas))), created.ID))
		return rec.Code, rec.Body.String()
	}
	if status, body := scale(3); status != http.StatusBadRequest {
		t.Fatalf("scale to 3 = %d %s", status, body)
	} else {
		wantJSON(t, body, `{"code":"PINNED_GPUS_TOO_FEW","error":"the pinned GPUs hold fewer replicas than requested","params":{"gpus":"0, 1","maximum":2,"per_replica":1,"replicas":3}}`)
	}
	if status, body := scale(2); status != http.StatusOK || !strings.Contains(body, `"replicas":2`) {
		t.Fatalf("scale to 2 = %d %s", status, body)
	}
	if status, body := scale(1); status != http.StatusOK {
		t.Fatalf("scale down to 1 = %d %s", status, body)
	}
}
