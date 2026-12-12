package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

// GWKS-1115: a PD deployment whose prefill instances run while no decode
// instance does answers 503 PD_DECODE_UNAVAILABLE, naming what is missing,
// instead of MODEL_NOT_READY, whose text sends the caller to the node
// connections. Every other state keeps the code it had: nothing running yet
// is MODEL_NOT_READY, every instance failed is DEPLOYMENT_START_FAILED. The
// served name stays in /v1/models throughout: the list is the names the
// gateway routes, as for a deployment that is starting or asleep.
func TestPDWithoutADecodeInstanceSaysSo(t *testing.T) {
	for _, tc := range []struct {
		name            string
		decode, prefill string
		want            string
	}{
		{"decode failed, prefill running", proto.InstFailed, proto.InstRunning, ErrorPDDecodeUnavailable},
		{"decode starting, prefill running", proto.InstStarting, proto.InstRunning, ErrorPDDecodeUnavailable},
		{"both starting", proto.InstStarting, proto.InstStarting, ErrorModelNotReady},
		{"decode failed, prefill starting", proto.InstFailed, proto.InstStarting, ErrorModelNotReady},
		{"both failed", proto.InstFailed, proto.InstFailed, ErrorDeploymentStartFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPDHarness(t, 1, "")
			for uuid, state := range map[string]string{"decode-0": tc.decode, "prefill-0": tc.prefill} {
				var err error
				if state == proto.InstFailed {
					err = h.st.SetInstanceFailed(uuid, proto.RuntimeFailure{Code: proto.ErrorContainerExited}, "container exited (code 1)")
				} else {
					err = h.st.SetInstanceState(uuid, state, "")
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			h.proxy.routes.rebuild()
			rec := h.do(t, "/v1/chat/completions", pdChat)
			var body struct {
				Error struct {
					Code   string         `json:"code"`
					Params map[string]any `json:"params"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("body %s: %v", rec.Body.String(), err)
			}
			if rec.Code != http.StatusServiceUnavailable || body.Error.Code != tc.want {
				t.Fatalf("response = %d %s, want 503 %s", rec.Code, rec.Body.String(), tc.want)
			}
			if tc.want == ErrorPDDecodeUnavailable && body.Error.Params["model"] != "pd" {
				t.Fatalf("params = %v, want the served name", body.Error.Params)
			}
			if len(h.decode.bodies) != 0 || len(h.prefills[0].bodies) != 0 {
				t.Fatal("a refused request reached an engine")
			}
			models := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.Header.Set("Authorization", "Bearer "+h.key)
			h.proxy.ModelsHandler()(models, req)
			var list struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if err := json.Unmarshal(models.Body.Bytes(), &list); err != nil || len(list.Data) != 1 || list.Data[0].ID != "pd" {
				t.Fatalf("/v1/models = %s (%v), want the served name listed", models.Body.String(), err)
			}
		})
	}
}
