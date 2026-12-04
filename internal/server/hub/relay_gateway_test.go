package hub

import (
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/proxy"
	"gpuworks.ai/gpuworks/internal/server/proxy/storeplane"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// heldEngine is an inference engine that takes a request and does not start
// its answer until the test ends: a long generation.
func heldEngine(t *testing.T) (port int, got chan struct{}) {
	t.Helper()
	got = make(chan struct{}, 4)
	held := make(chan struct{})
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		got <- struct{}{}
		select {
		case <-held:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(held); engine.Close() })
	return engine.Listener.Addr().(*net.TCPAddr).Port, got
}

// The gateway's answer to an inference request in flight on a relayed session
// the leader ends as relay_lost, before the engine started its answer: the
// retryable 503 DATA_LANE_UNAVAILABLE with Retry-After, at once, through the
// real gateway, the real hub and the real relay over a cut member route.
//
//	go test ./internal/server/hub -count=1 -run '^TestGatewayAnswersARequestOnALostRelayWithARetryable503$'
func TestGatewayAnswersARequestOnALostRelayWithARetryable503(t *testing.T) {
	c := newRouteCut(t)
	// The gateway may try the node again; with the agent not back, a short
	// wait for its next session ends that try.
	c.h.waits.tunnelBudget = 200 * time.Millisecond
	port, got := heldEngine(t)
	st := c.h.store
	node, err := st.NodeByUUID(c.uuid)
	if err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/relay-lost", Revision: "main", Name: "relay-lost"})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := st.CreateDeployment(&store.Deployment{ModelID: model.ID, NodeID: node.ID, ServedName: "relay-lost", Engine: "vllm", State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&store.Instance{UUID: "relay-lost-instance", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning, APIPort: port}); err != nil {
		t.Fatal(err)
	}
	key, err := st.CreateAPIKey("relay-lost", 0)
	if err != nil {
		t.Fatal(err)
	}
	gateway := proxy.New(storeplane.New(st), network.New(st, network.StoreCatalog{Store: st}), c.h, slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
	t.Cleanup(gateway.Close)

	c.startAgent()
	old, _ := c.session(nil)
	type answer struct {
		code   int
		header http.Header
		body   string
	}
	answered := make(chan answer, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"relay-lost"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		gateway.Handler()(rec, req)
		answered <- answer{rec.Code, rec.Header(), rec.Body.String()}
	}()
	select {
	case <-got:
	case <-time.After(sessionEndWait):
		t.Fatal("the request never reached the engine")
	}

	c.f.hole.cut.Store(true)
	ctrl := func(k *livenessTick) bool { return k.s == old && k.checked == old.ysess }
	c.clock.await(t, func(k *livenessTick) bool {
		return ctrl(k) && k.d == time.Duration(livenessPingInterval.Load())
	}, "the next ping after the cut").fire()
	c.clock.await(t, func(k *livenessTick) bool {
		return ctrl(k) && k.d == time.Duration(livenessPingTimeout.Load())
	}, "the unanswered ping's deadline").fire()
	fired := time.Now()

	var a answer
	select {
	case a = <-answered:
	case <-time.After(sessionEndWait):
		t.Fatal("the gateway did not answer the request on the lost relay")
	}
	if took := time.Since(fired); took >= 4*time.Second {
		t.Fatalf("the gateway answered %s after the verdict", took)
	}
	if got := old.endedFor(); got != endRelayLost {
		t.Fatalf("the session ended as %q, want %q", got, endRelayLost)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(a.body), &body)
	if a.code != http.StatusServiceUnavailable || body.Error.Code != proxy.ErrorDataLaneUnavailable || a.header.Get("Retry-After") == "" {
		t.Fatalf("the gateway answered %d %q Retry-After=%q; want 503 %s with Retry-After", a.code, a.body, a.header.Get("Retry-After"), proxy.ErrorDataLaneUnavailable)
	}
}
