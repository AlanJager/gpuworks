package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/webterm"
)

// bridgeSessions is the store as the terminal manager sees it, recording how
// each session was closed.
type bridgeSessions struct {
	mu     sync.Mutex
	closed []string
}

func (*bridgeSessions) TerminalSettings() store.TerminalSettings {
	return store.TerminalSettings{Enabled: true, IdleTimeoutMin: 15, MaxPerNode: 4, MaxGlobal: 8}
}

func (*bridgeSessions) CreateTerminalSession(s *store.TerminalSession) (*store.TerminalSession, error) {
	s.ID = 1
	return s, nil
}

func (b *bridgeSessions) CloseTerminalSession(_ uint, _, _ int64, reason string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = append(b.closed, reason)
	return nil
}

// pumpAgent runs pumpAgentToClient between a browser WebSocket and an agent
// stream (a net.Pipe, as a yamux stream looks), returns the pump's close
// reason and every message the browser received.
func pumpAgent(t *testing.T, agent func(stream net.Conn)) (string, []websocket.MessageType, [][]byte) {
	t.Helper()
	mgr := webterm.New(&bridgeSessions{})
	sess, err := mgr.Begin(webterm.Request{UserID: 1, NodeUUID: "node-1", Target: "host"})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close(webterm.ReasonClientClosed)
	reason := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		serverSide, agentSide := net.Pipe()
		go agent(agentSide)
		reason <- pumpAgentToClient(r.Context(), &termWriter{c: c}, serverSide, sess)
		_ = c.Close(websocket.StatusNormalClosure, "session ended")
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	var types []websocket.MessageType
	var payloads [][]byte
	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			break
		}
		types = append(types, typ)
		payloads = append(payloads, data)
	}
	return <-reason, types, payloads
}

// A stream from the agent that ends without the shell's exit was cut under the
// shell: the browser is told so with a coded cause it localizes (GWKS-769),
// and the audit records the node as gone.
func TestTerminalAgentStreamCutSendsTheCause(t *testing.T) {
	reason, types, payloads := pumpAgent(t, func(stream net.Conn) {
		_ = proto.WriteTermFrame(stream, proto.TermData, []byte("$ "))
		_ = stream.Close()
	})
	if reason != webterm.ReasonNodeGone {
		t.Fatalf("close reason = %q, want %q", reason, webterm.ReasonNodeGone)
	}
	if len(payloads) != 2 || types[0] != websocket.MessageBinary || string(payloads[0]) != "$ " || types[1] != websocket.MessageText {
		t.Fatalf("browser got %v %q", types, payloads)
	}
	want := `{"type":"exit","code":-1,"cause":{"code":"TERMINAL_AGENT_DISCONNECTED","message":"the connection to the node's agent ended, so the terminal session ended; reconnecting opens a new shell"}}`
	if string(payloads[1]) != want {
		t.Fatalf("exit message = %s\nwant %s", payloads[1], want)
	}
}

// The shell's own exit is passed on as it was, with no cause: nothing was cut.
func TestTerminalShellExitCarriesNoCause(t *testing.T) {
	reason, _, payloads := pumpAgent(t, func(stream net.Conn) {
		_ = proto.WriteTermFrame(stream, proto.TermExit, proto.EncodeExit(0, ""))
		_ = stream.Close()
	})
	if reason != webterm.ReasonShellExited {
		t.Fatalf("close reason = %q, want %q", reason, webterm.ReasonShellExited)
	}
	if len(payloads) != 1 {
		t.Fatalf("browser got %q", payloads)
	}
	var msg map[string]any
	if err := json.Unmarshal(payloads[0], &msg); err != nil {
		t.Fatal(err)
	}
	if msg["type"] != "exit" || msg["code"] != float64(0) || msg["cause"] != nil {
		t.Fatalf("exit message = %s", payloads[0])
	}
}
