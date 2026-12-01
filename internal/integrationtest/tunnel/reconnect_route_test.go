package tunnel_test

import (
	"io"
	"net/http"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/testenv"
)

// The whole chain as production wires it — the real hub, storeplane.Tunnels,
// the gateway, a real agent over a link that is cut: a request that arrives
// while the only replica's agent is reconnecting (the hub has dropped its
// session, the agent has not dialled back yet) is served once the agent is
// back, instead of being refused as offline.
func TestRequestDuringAnAgentReconnectIsServedThroughTheRealHub(t *testing.T) {
	env := testenv.New(t)
	link := env.NewShapedLink(t, testenv.ShapedLinkConfig{RateMbps: 200, RTT: time.Millisecond})
	node := env.AddNode("reconnect", testenv.WithGPUs(1, testenv.GPUSpec{Model: "A100", VRAMMB: 24576}), testenv.WithShapedLink(link), testenv.WithServerURL(link.URL()))
	env.WaitNodeOnline(t, node.Name)
	tgt := deployBulk(t, env, node)
	if got := streamProxyBulk(t, env, tgt, 1<<10); got != 1<<10 {
		t.Fatalf("warm-up read %d bytes", got)
	}

	// Cut the agent's connections and wait until the hub has let go of its
	// session: the agent then waits its reconnect backoff before it dials.
	link.Drop()
	deadline := time.Now().Add(5 * time.Second)
	for env.Hub().Online(node.UUID) {
		if time.Now().After(deadline) {
			t.Fatal("the hub never dropped the cut session")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !env.Hub().Reconnecting(node.UUID) {
		t.Fatal("a node cut a moment ago is not reconnecting to the hub")
	}

	start := time.Now()
	resp, err := bulkGet(&http.Client{Timeout: 20 * time.Second}, env.URL(), tgt.key, tgt.served, 7, 1<<10)
	if err != nil {
		t.Fatalf("request during the reconnect: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d body %s; want the request served once the agent reconnected", resp.StatusCode, body)
	}
	if len(body) != 1<<10 {
		t.Fatalf("read %d bytes, want %d", len(body), 1<<10)
	}
	t.Logf("served %s after the request arrived with no session", time.Since(start).Round(time.Millisecond))
	if !env.Hub().Online(node.UUID) {
		t.Fatal("served while the hub still has no session for the node")
	}
}
