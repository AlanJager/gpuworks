package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Write routes that answer success to a body carrying a key no request
// declares, and why that is not a request field being ignored.
var writeRoutesWithoutAJSONRequest = map[string]string{
	"POST /api/v1/auth/activity":                 "takes no body",
	"POST /api/v1/deployments/{id}/start":        "takes no body",
	"POST /api/v1/deployments/{id}/stop":         "takes no body",
	"POST /api/v1/nodes/{uuid}/token/regenerate": "takes no body",
	"POST /api/v1/updates/prefetch":              "takes no body",
	"POST /api/v1/images/sync":                   "takes no body",
	"POST /api/v1/inference-templates/evaluate":  "a YAML catalog, answered with its own validation errors",
	"PUT /api/v1/settings/{key}":                 "an untyped setting stores the document whole",
}

// No management write route takes a JSON body carrying a key its request does
// not declare (docs/reference/api-conventions.md, 请求体): it is refused by
// the key's name, or the route refuses the request before reading a body
// (the resource or the service the fixture lacks). Every route that reads
// one here answers REQUEST_FIELD_UNKNOWN on field gwks_unknown_probe.
func TestNoWriteRouteTakesABodyKeyItDoesNotDeclare(t *testing.T) {
	st, signer, token := monitorTestToken(t)
	deploy.SetDefaultImage("vllm", "example/vllm:test")
	r := Router(Deps{Store: st, AuthSigner: signer, Monitor: &fakeMonitorService{}})
	// Route parameters are all "1": the first node, model and deployment.
	if _, err := st.RegisterNode("1", store.HashToken("token"), "1"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateNodeStatus("1", proto.NodeStatus{
		Sys:  proto.SysInfo{Hostname: "1", Arch: "amd64", GPUVendor: "nvidia", Framework: "cuda", FrameworkVersion: "12.4"},
		GPUs: []proto.GPUInfo{{Index: 0, Name: "NVIDIA H100", Vendor: "nvidia", ArchID: "sm_90", ComputeCapability: "9.0", MemoryTotalBytes: 80 << 30, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/strict", Revision: "main", Name: "strict", WeightBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	send := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	if rec := send(http.MethodPost, "/api/v1/deployments", fmt.Sprintf(`{"name":"strict","model_id":%d,"engine":"vllm","node_uuid":"1","quick_params":{}}`, model.ID)); rec.Code != http.StatusCreated {
		t.Fatalf("seed deployment = %d %s", rec.Code, rec.Body)
	}
	param := regexp.MustCompile(`\{[^}]+\}`)
	refusedByName := 0
	_ = chi.Walk(r.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if (method != http.MethodPost && method != http.MethodPut && method != http.MethodPatch) || !strings.HasPrefix(route, "/api/v1/") {
			return nil
		}
		// Routes that would end the test's own session or process.
		if route == "/api/v1/auth/logout" || route == "/api/v1/server/restart" || strings.HasPrefix(route, "/api/v1/users/") {
			return nil
		}
		rec := send(method, param.ReplaceAllString(strings.TrimSuffix(route, "/*"), "1"), `{"gwks_unknown_probe":1}`)
		var answer struct {
			Code   string         `json:"code"`
			Params map[string]any `json:"params"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &answer)
		key := method + " " + route
		switch {
		case answer.Code == ErrorRequestFieldUnknown:
			if rec.Code != http.StatusBadRequest || answer.Params["field"] != "gwks_unknown_probe" {
				t.Errorf("%s = %d %s, want 400 naming gwks_unknown_probe", key, rec.Code, rec.Body)
			}
			refusedByName++
		case rec.Code < 300:
			if _, ok := writeRoutesWithoutAJSONRequest[key]; !ok {
				t.Errorf("%s took a body with a key no request declares: %d %s", key, rec.Code, rec.Body)
			}
		case rec.Code == http.StatusBadRequest && answer.Code == ErrorFieldInvalid && answer.Params["field"] == "body":
			t.Errorf("%s answered an unknown key as a body that is not JSON: %s", key, rec.Body)
		}
		return nil
	})
	// The routes this fixture lets reach their body; a route that stops
	// reading one strictly lowers the count.
	if refusedByName < 106 {
		t.Errorf("%d write routes refused the unknown key by name, want at least 106", refusedByName)
	}
}
