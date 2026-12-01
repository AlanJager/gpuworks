package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

type bodyProbeRole struct {
	TP    int             `json:"tp"`
	Units []bodyProbeUnit `json:"units"`
}

type bodyProbeUnit struct {
	NodeUUID string `json:"node_uuid"`
	GPUs     []int  `json:"gpus"`
}

type bodyProbeBase struct {
	Name string `json:"name"`
}

type bodyProbe struct {
	bodyProbeBase
	Enabled  *bool                    `json:"enabled,omitempty"`
	Roles    map[string]bodyProbeRole `json:"roles"`
	Open     map[string]any           `json:"open"`
	Raw      json.RawMessage          `json:"raw"`
	Count    int                      `json:"count,string,omitempty"`
	Untagged string
	Skipped  string `json:"-"`
}

func decodeProbe(t *testing.T, body string, rule jsonBody) (*httptest.ResponseRecorder, bodyProbe, bool) {
	t.Helper()
	var out bodyProbe
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	ok := decodeJSONBodyAs(rec, req, &out, rule)
	return rec, out, ok
}

type productAnswer struct {
	Code   string         `json:"code"`
	Error  string         `json:"error"`
	Params map[string]any `json:"params"`
}

func answerOf(t *testing.T, rec *httptest.ResponseRecorder) productAnswer {
	t.Helper()
	var answer productAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatalf("answer %q: %v", rec.Body.String(), err)
	}
	return answer
}

// A body the request takes decodes: names match as encoding/json matches
// them (case-insensitively), an embedded struct's fields are the body's own,
// and an open field (any, map[string]any, json.RawMessage) takes any keys.
func TestDecodeJSONBodyTakesTheRequestsOwnKeys(t *testing.T) {
	rec, out, ok := decodeProbe(t, `{"name":"a","ENABLED":true,"roles":{"prefill":{"tp":1,"units":[{"node_uuid":"n1","gpus":[0]}]}},"open":{"anything":{"deep":1}},"raw":{"x":[1]},"count":"3","Untagged":"u"}`, jsonBody{})
	if !ok {
		t.Fatalf("refused: %d %s", rec.Code, rec.Body)
	}
	if out.Name != "a" || out.Enabled == nil || !*out.Enabled || out.Roles["prefill"].Units[0].NodeUUID != "n1" || out.Count != 3 || out.Untagged != "u" {
		t.Fatalf("decoded %+v", out)
	}
}

// A key the request does not declare, at any depth, is refused with its path
// in params.field; a value of the wrong JSON type with its path and the type
// the request takes there.
func TestDecodeJSONBodyRefusesByFieldPath(t *testing.T) {
	for _, tc := range []struct {
		name, body, code, field, expected string
	}{
		{"top-level unknown", `{"name":"a","pd_mode":"x"}`, ErrorRequestFieldUnknown, "pd_mode", ""},
		{"first unknown in key order", `{"zeta":1,"alpha":2}`, ErrorRequestFieldUnknown, "alpha", ""},
		{"unknown in a map value", `{"roles":{"prefill":{"tp":1,"bogus":1}}}`, ErrorRequestFieldUnknown, "roles.prefill.bogus", ""},
		{"unknown in an array element", `{"roles":{"decode":{"units":[{"node_uuid":"n"},{"node":"n"}]}}}`, ErrorRequestFieldUnknown, "roles.decode.units[1].node", ""},
		{"ignored field is unknown", `{"Skipped":"x"}`, ErrorRequestFieldUnknown, "Skipped", ""},
		{"wrong type at the top", `{"name":3}`, ErrorRequestFieldType, "name", "string"},
		{"wrong type of a pointer", `{"enabled":"yes"}`, ErrorRequestFieldType, "enabled", "boolean"},
		{"wrong type deep", `{"roles":{"prefill":{"units":[{"gpus":["0"]}]}}}`, ErrorRequestFieldType, "roles.prefill.units[0].gpus[0]", "number"},
		{"wrong type of an object", `{"roles":[]}`, ErrorRequestFieldType, "roles", "object"},
		{"body of the wrong type", `[1]`, ErrorRequestFieldType, "body", "object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, _, ok := decodeProbe(t, tc.body, jsonBody{})
			if ok || rec.Code != http.StatusBadRequest {
				t.Fatalf("decode = %v %d %s, want 400", ok, rec.Code, rec.Body)
			}
			answer := answerOf(t, rec)
			if answer.Code != tc.code || answer.Params["field"] != tc.field {
				t.Fatalf("answer %+v, want %s on %s", answer, tc.code, tc.field)
			}
			if expected, _ := answer.Params["expected"].(string); expected != tc.expected {
				t.Fatalf("expected = %q, want %q", expected, tc.expected)
			}
			if !strings.Contains(answer.Error, tc.field) {
				t.Fatalf("the English fallback does not name the field: %q", answer.Error)
			}
		})
	}
}

// What is not a body of one JSON value keeps its answer: 400 FIELD_INVALID
// on field body for broken or concatenated JSON and an empty required body,
// 413 for one over the limit. An endpoint may answer those its own way,
// but a field it refuses is answered by field all the same.
func TestDecodeJSONBodyKeepsTheAnswerForBodiesThatAreNotJSON(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		rule       jsonBody
		status     int
	}{
		{"syntax", `{"name":`, jsonBody{}, http.StatusBadRequest},
		{"concatenated", `{"name":"a"}{"name":"b"}`, jsonBody{}, http.StatusBadRequest},
		{"empty", ``, jsonBody{}, http.StatusBadRequest},
		{"blank", " \n", jsonBody{}, http.StatusBadRequest},
		{"too large", `{"name":"` + strings.Repeat("x", 64) + `"}`, jsonBody{Limit: 32}, http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, _, ok := decodeProbe(t, tc.body, tc.rule)
			if ok || rec.Code != tc.status {
				t.Fatalf("decode = %v %d %s, want %d", ok, rec.Code, rec.Body, tc.status)
			}
			if answer := answerOf(t, rec); answer.Code != ErrorFieldInvalid || answer.Params["field"] != "body" {
				t.Fatalf("answer %+v", answer)
			}
		})
	}
	own := jsonBody{Invalid: func(w http.ResponseWriter, _ error) {
		writeProductError(w, http.StatusBadRequest, messages.ErrorBadRequest, "own", nil)
	}}
	if rec, _, _ := decodeProbe(t, `{`, own); answerOf(t, rec).Code != messages.ErrorBadRequest {
		t.Fatalf("the endpoint's own answer was not used: %s", rec.Body)
	}
	if rec, _, _ := decodeProbe(t, `{"bogus":1}`, own); answerOf(t, rec).Code != ErrorRequestFieldUnknown {
		t.Fatalf("an unknown field was not answered by field: %s", rec.Body)
	}
}

// An optional body may be left out; one that is there is read as strictly.
func TestDecodeJSONBodyOptional(t *testing.T) {
	for _, body := range []string{"", "  "} {
		if rec, _, ok := decodeProbe(t, body, jsonBody{Optional: true}); !ok {
			t.Fatalf("empty optional body %q refused: %s", body, rec.Body)
		}
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Body = nil
	var out bodyProbe
	if !decodeJSONBodyAs(rec, req, &out, jsonBody{Optional: true}) {
		t.Fatalf("a request without a body refused: %s", rec.Body)
	}
	if rec, _, ok := decodeProbe(t, `{"bogus":1}`, jsonBody{Optional: true}); ok || answerOf(t, rec).Code != ErrorRequestFieldUnknown {
		t.Fatalf("an optional body with an unknown key = %v %s", ok, rec.Body)
	}
}

// A body an agent sends may carry fields a newer agent added: they are
// ignored, and a value of the wrong type is still refused by field.
func TestDecodeJSONBodyFromAnAgentIgnoresKeysTheServerPredates(t *testing.T) {
	rec, out, ok := decodeProbe(t, `{"name":"a","added_later":{"x":1}}`, jsonBody{FromAgent: true})
	if !ok || out.Name != "a" {
		t.Fatalf("decode = %v %+v %s", ok, out, rec.Body)
	}
	rec, _, ok = decodeProbe(t, `{"added_later":1,"name":2}`, jsonBody{FromAgent: true})
	if ok || answerOf(t, rec).Code != ErrorRequestFieldType || answerOf(t, rec).Params["field"] != "name" {
		t.Fatalf("a wrong type from an agent = %v %s", ok, rec.Body)
	}
}

// A deploy request's placement is a typed document (placement.Document), so
// the walker names its keys and values at every depth, PD roles included,
// and a fraction where a degree goes is named as the integer it must be
// (GWKS-582/589/596).
func TestDeployRequestPlacementIsReadByFieldPath(t *testing.T) {
	for _, tc := range []struct {
		body, code, field, expected string
	}{
		{`{"placement":{"gpus":[0],"nnodes":2}}`, ErrorRequestFieldUnknown, "placement.nnodes", ""},
		{`{"placement":{"tp":"2"}}`, ErrorRequestFieldType, "placement.tp", "number"},
		{`{"placement":{"tp":1.5}}`, ErrorRequestFieldType, "placement.tp", "integer"},
		{`{"placement":{"gpus":[0,"1"]}}`, ErrorRequestFieldType, "placement.gpus[1]", "number"},
		{`{"placement":{"pd":{"mode":"vllm-nixl","roles":{"decode":{"replicas":1,"units":[]}}}}}`, ErrorRequestFieldUnknown, "placement.pd.roles.decode.replicas", ""},
		{`{"placement":{"units":[{"node_uuid":"a","followers":[{"node":"b"}]}]}}`, ErrorRequestFieldUnknown, "placement.units[0].followers[0].node", ""},
	} {
		t.Run(tc.field, func(t *testing.T) {
			rec := httptest.NewRecorder()
			var req dto.DeployRequest
			if decodeJSONBody(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body)), &req) || rec.Code != http.StatusBadRequest {
				t.Fatalf("%s decoded (%d %s), want 400", tc.body, rec.Code, rec.Body)
			}
			answer := answerOf(t, rec)
			if answer.Code != tc.code || answer.Params["field"] != tc.field {
				t.Fatalf("answer %+v, want %s on %s", answer, tc.code, tc.field)
			}
			if expected, _ := answer.Params["expected"].(string); expected != tc.expected {
				t.Fatalf("expected = %q, want %q", expected, tc.expected)
			}
		})
	}
	var req dto.DeployRequest
	rec := httptest.NewRecorder()
	body := `{"placement":{"gpus":[0,1],"gpu_indexes":[2],"tp":2,"pp":1,"units":[{"node_uuid":"a"}]}}`
	if !decodeJSONBody(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), &req) {
		t.Fatalf("a placement of declared keys was refused: %s", rec.Body)
	}
	if req.Placement == nil || *req.Placement.TP != 2 || *req.Placement.PP != 1 || len(req.Placement.GPUs) != 2 || len(req.Placement.Units) != 1 {
		t.Fatalf("decoded placement = %+v", req.Placement)
	}
}
