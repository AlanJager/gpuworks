package hub

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
)

// dialCtrlLaneWithCaps is dialCtrlLane with the hello declaring caps. A
// background reader keeps the ctrl stream drained and closes synced once the
// desired-state replay has arrived.
func dialCtrlLaneWithCaps(t *testing.T, srv *httptest.Server, token string, caps []string) (ctrlSess *yamux.Session, reg proto.Registered, synced <-chan struct{}) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/agent/connect?lane=ctrl"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial ctrl: %v", err)
	}
	netConn := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	ysess, err := yamux.Client(netConn, laneYamuxConfig(proto.LaneCtrl, io.Discard), nil)
	if err != nil {
		t.Fatalf("yamux: %v", err)
	}
	t.Cleanup(func() { _ = ysess.Close() })
	ctrl, err := ysess.OpenStream(context.Background())
	if err != nil {
		t.Fatalf("open ctrl: %v", err)
	}
	hdr, _ := json.Marshal(proto.StreamHeader{Kind: proto.StreamCtrl})
	_, _ = ctrl.Write(append(hdr, '\n'))
	_ = json.NewEncoder(ctrl).Encode(proto.Envelope{T: proto.THello, D: mustJSON(t, proto.Hello{ProtoMin: 1, ProtoMax: 1, NodeToken: token, Caps: caps})})
	dec := json.NewDecoder(ctrl)
	readEnvelopeInto(t, dec, proto.TRegistered, &reg)
	readEnvelopeInto(t, dec, proto.THello, nil)
	replayed := make(chan struct{})
	go func() {
		seen := false
		for {
			var env proto.Envelope
			if dec.Decode(&env) != nil {
				return
			}
			if env.T == proto.TStateSync && !seen {
				seen = true
				close(replayed)
			}
		}
	}()
	return ysess, reg, replayed
}

// TestDataLaneEndsWhenItsCtrlConnectionEndsBeforeTheLeaderChangeDrop is the
// teardown order GWKS-645 hit on the member that stopped leading: the relay
// in front of the agent moves to the new leader and closes its end of the
// relayed ctrl connection first, so the session deregisters on its own; the
// member's leader observation runs DropSessions a moment later and finds no
// session to close. The data lane, which the relay does not carry, must not
// outlive its ctrl session (ADR 0024): it closes, or retires for an agent that
// declared the capability (ADR 0096), so the agent dials a new one that the
// new leader's session can take. Left open, the agent keeps using a lane bound
// to a session no member holds and never redials, and every storage transfer
// to the node answers data lane unavailable.
func TestDataLaneEndsWhenItsCtrlConnectionEndsBeforeTheLeaderChangeDrop(t *testing.T) {
	shortRetirePoll(t)
	for _, retires := range []bool{true, false} {
		t.Run(map[bool]string{true: "declared", false: "not_declared"}[retires], func(t *testing.T) {
			h := newTestHub(t)
			logs := &retireLog{}
			h.log = slog.New(slog.NewTextHandler(logs, nil))
			uuid, token := newTestNode(t, h.store)
			srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
			t.Cleanup(srv.Close)
			t.Cleanup(h.StopSessions)

			var caps []string
			if retires {
				caps = []string{proto.CapDataLaneRetire}
			}
			ctrl, reg, synced := dialCtrlLaneWithCaps(t, srv, token, caps)
			lane := dialDataLane(t, srv, proto.DataHello{NodeToken: token, SessionID: reg.SessionID})
			agent := serveLaneAgent(lane)
			waitFor(t, 5*time.Second, func() bool { return h.DataLaneState(uuid) == "attached" }, "the data lane to attach")

			// The relay closes its end of the ctrl connection; the session
			// deregisters before anything else runs.
			// The session has sent what it sends on connecting, so nothing
			// it writes to the closed ctrl stream ends it by a failed write.
			select {
			case <-synced:
			case <-time.After(5 * time.Second):
				t.Fatal("no desired-state replay on the ctrl stream")
			}
			_ = ctrl.Close()
			waitFor(t, 5*time.Second, func() bool { return h.SessionCount() == 0 }, "the ctrl session to deregister")
			// The leader observation that follows finds nothing to close.
			h.DropSessions()

			select {
			case <-lane.CloseChan():
			case <-time.After(5 * time.Second):
				t.Fatalf("the data lane is still open %s after its ctrl session ended", 5*time.Second)
			}
			if retires {
				if n := agent.notices.Load(); n != 1 {
					t.Fatalf("lane.retire notices = %d, want 1", n)
				}
				waitFor(t, 5*time.Second, func() bool { return len(logs.lines("data lane retired")) == 1 }, "the retirement end line")
				if start := logs.lines("data lane retiring"); len(start) != 1 || !strings.Contains(start[0], "reason="+retireSessionClosed) {
					t.Fatalf("retirement start lines = %q", start)
				}
			} else if n := agent.notices.Load(); n != 0 {
				t.Fatalf("an agent without the capability got %d lane.retire notices", n)
			}
		})
	}
}
