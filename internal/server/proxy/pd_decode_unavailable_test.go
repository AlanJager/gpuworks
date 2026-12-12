package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-1115: a PD deployment with a prefill instance serving (running, awake,
// on a connected node, not draining) and no decode instance running, starting
// or waking answers 503 PD_DECODE_UNAVAILABLE, naming what is missing,
// instead of MODEL_NOT_READY, whose text sends the caller to the node
// connections. A decode instance that is still starting is an ordinary start:
// it keeps MODEL_NOT_READY, as does a prefill that is draining; a prefill
// whose node is offline is MODEL_NODE_OFFLINE; every instance failed is
// DEPLOYMENT_START_FAILED. The served name stays in /v1/models throughout:
// the list is the names the gateway routes, as for a deployment that is
// starting or asleep.
func TestPDWithoutADecodeInstanceSaysSo(t *testing.T) {
	const noPrefillUnits = `{"pd":{"mode":"vllm-nixl","roles":{"prefill":{"units":[]},"decode":{"units":[{"node_uuid":"node-pd"}]}}}}`
	for _, tc := range []struct {
		name            string
		decode, prefill string
		offline         bool
		placement       string
		want            string
	}{
		{name: "decode failed, prefill serving", decode: proto.InstFailed, prefill: proto.InstRunning, want: `{"error":{"message":"PD deployment pd has prefill instances running but no decode instance that is running or starting; see the decode instances of the deployment","type":"server_error","code":"PD_DECODE_UNAVAILABLE","param":null,"params":{"model":"pd"}}}`},
		{name: "decode stopped, prefill serving", decode: proto.InstStopped, prefill: proto.InstRunning, want: `"code":"PD_DECODE_UNAVAILABLE"`},
		{name: "decode starting, prefill serving", decode: proto.InstStarting, prefill: proto.InstRunning, want: `{"error":{"message":"no reachable running instance for pd; check deployment status and node connectivity","type":"server_error","code":"MODEL_NOT_READY","param":null,"params":{"model":"pd"}}}`},
		{name: "decode pulling, prefill serving", decode: proto.InstPulling, prefill: proto.InstRunning, want: `"code":"MODEL_NOT_READY"`},
		{name: "decode failed, prefill on an offline node", decode: proto.InstFailed, prefill: proto.InstRunning, offline: true, want: `"code":"MODEL_NODE_OFFLINE"`},
		{name: "decode failed, prefill draining", decode: proto.InstFailed, prefill: proto.InstRunning, placement: noPrefillUnits, want: `"code":"MODEL_NOT_READY"`},
		{name: "both starting", decode: proto.InstStarting, prefill: proto.InstStarting, want: `"code":"MODEL_NOT_READY"`},
		{name: "decode failed, prefill starting", decode: proto.InstFailed, prefill: proto.InstStarting, want: `"code":"MODEL_NOT_READY"`},
		{name: "both failed", decode: proto.InstFailed, prefill: proto.InstFailed, want: `"code":"DEPLOYMENT_START_FAILED"`},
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
			if tc.placement != "" {
				if err := h.st.DB().Model(&store.Deployment{}).Where("id = ?", h.dep.ID).Update("placement", tc.placement).Error; err != nil {
					t.Fatal(err)
				}
			}
			h.hub.setOffline(tc.offline)
			h.proxy.routes.rebuild()
			rec := h.do(t, "/v1/chat/completions", pdChat)
			body := strings.TrimSpace(rec.Body.String())
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("response = %d %s, want 503", rec.Code, body)
			}
			// A whole body is compared as the wire carries it; a fragment
			// names the code of a case that pins nothing else.
			if strings.HasPrefix(tc.want, "{") && body != tc.want || !strings.Contains(body, tc.want) {
				t.Fatalf("503 body = %s\nwant %s", body, tc.want)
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
