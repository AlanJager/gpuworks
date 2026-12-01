package hub

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
)

// The server address a real agent dials is kept on its live connection for
// an operator to adopt, never written to the node by itself: anyone holding
// the token could report any address. A smoke handshake (doctor
// --connectivity, which may name a temporary --server) leaves no session and
// so reports nothing, and an offline node reports nothing.
func TestAgentConnectionReportsTheDialedServerURL(t *testing.T) {
	h := newTestHub(t)
	uuid, token := newTestNode(t, h.store)
	if err := h.store.SetNodeServerURL(uuid, "http://10.0.0.9:8800"); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(hServe(h))
	t.Cleanup(ts.Close)
	stored := func() string {
		t.Helper()
		n, err := h.store.NodeByUUID(uuid)
		if err != nil {
			t.Fatal(err)
		}
		return n.ServerURL
	}
	if got := h.DialedServerURL(uuid); got != "" {
		t.Fatalf("offline node reports %q", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	smoke := agentconn.New(agentconn.Credentials{ServerURL: ts.URL, NodeToken: token, Smoke: true}, nil, nil, emptyProber{}, slog.Default())
	if err := smoke.Run(ctx); err != nil {
		t.Fatalf("smoke handshake: %v", err)
	}
	if got := h.DialedServerURL(uuid); got != "" {
		t.Fatalf("smoke handshake reported %q", got)
	}

	done := make(chan error, 1)
	agent := agentconn.New(agentconn.Credentials{ServerURL: ts.URL + "/", NodeToken: token}, nil, noopHandlers{}, emptyProber{}, slog.Default())
	go func() { done <- agent.Run(ctx) }()
	waitFor(t, 10*time.Second, func() bool { return h.Online(uuid) }, "the agent to connect")
	if got := h.DialedServerURL(uuid); got != ts.URL {
		t.Fatalf("dialed server url = %q, want %q", got, ts.URL)
	}
	if got := stored(); got != "http://10.0.0.9:8800" {
		t.Fatalf("the report was written to the node: server_url = %q", got)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("agent did not stop")
	}
	waitFor(t, 5*time.Second, func() bool { return !h.Online(uuid) }, "the session to end")
	if got := h.DialedServerURL(uuid); got != "" {
		t.Fatalf("disconnected node reports %q", got)
	}
}
