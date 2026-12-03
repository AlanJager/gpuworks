package hub

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

type recordingDetailSink struct {
	mu   sync.Mutex
	left []string
}

func (r *recordingDetailSink) Handle(string, proto.BenchmarkStatus) {}

func (r *recordingDetailSink) NodeLeft(uuid string) {
	r.mu.Lock()
	r.left = append(r.left, uuid)
	r.mu.Unlock()
}

func (r *recordingDetailSink) departures() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.left...)
}

// The detail sink is told a node left only when its session ended because
// this member stopped leading, and only after the session left the table:
// then none of the node's detail chunks reach this member any more (ADR 0117
// decision 5). A closed connection or a replacement keeps the staging, since
// the agent may resume on this member.
func TestBenchmarkDetailSinkLearnsOnlyOfLeadershipEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(h *Hub, srv *httptest.Server, token string, s *Session)
		want int
	}{
		{"leader_changed", func(h *Hub, _ *httptest.Server, _ string, _ *Session) { h.DropSessions() }, 1},
		{"session_closed", func(_ *Hub, _ *httptest.Server, _ string, s *Session) { s.End(retireSessionClosed) }, 0},
		{"session_replaced", func(_ *Hub, srv *httptest.Server, token string, _ *Session) { dialCtrlLane(t, srv, token) }, 0},
		{"revoked", func(h *Hub, _ *httptest.Server, _ string, s *Session) { h.Kick(s.NodeUUID) }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHub(t)
			sink := &recordingDetailSink{}
			h.SetBenchmarkDetailSink(sink)
			uuid, token := newTestNode(t, h.store)
			srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
			t.Cleanup(srv.Close)
			dialCtrlLane(t, srv, token)
			first := h.session(uuid)
			if first == nil {
				t.Fatal("no session registered")
			}
			tc.end(h, srv, token, first)
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) && len(sink.departures()) < tc.want {
				time.Sleep(10 * time.Millisecond)
			}
			// Give a wrong call the same time to show up.
			time.Sleep(200 * time.Millisecond)
			got := sink.departures()
			if len(got) != tc.want || (tc.want == 1 && got[0] != uuid) {
				t.Fatalf("NodeLeft calls %v, want %d for %s", got, tc.want, uuid)
			}
			if tc.want == 1 && h.session(uuid) == first {
				t.Fatal("NodeLeft ran while the session was still in the table")
			}
		})
	}
}
