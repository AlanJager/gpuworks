//go:build linux && dqlite && hamatrix

package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// The tests in this file hold the request rules of the handover matrix to
// members that are plain HTTP servers, without a cluster: which answers a
// judged request is sent again on, and which it stops at.
//
//	go test -tags=dqlite,nosqlite3,hamatrix ./internal/server/cli -count=1 -run '^TestHandoverRequestRule'

// fakeMember is a member whose server answers with handler, counting the
// requests it read.
type fakeMember struct {
	*clusterServeMember
	reads atomic.Int64
}

func newFakeMember(t *testing.T, name string, handler http.HandlerFunc) *fakeMember {
	t.Helper()
	m := &fakeMember{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		m.reads.Add(1)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	// A started command whose exit is never reported: the member runs.
	m.clusterServeMember = &clusterServeMember{name: name, http: strings.TrimPrefix(server.URL, "http://"), server: &exec.Cmd{}, exited: make(chan error, 1)}
	return m
}

func fakeCluster(members ...*fakeMember) *handoverCluster {
	c := &handoverCluster{token: "token"}
	for _, m := range members {
		c.members = append(c.members, m.clusterServeMember)
	}
	return c
}

// refusing answers 503 with a reason and a time to ask again.
func refusing(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set(proto.RefusalHeader, "not_leader")
	w.Header().Set("Retry-After", "1")
	w.WriteHeader(http.StatusServiceUnavailable)
}

// losingTheAnswer reads the request and drops the connection without an
// answer: the request may have been committed.
func losingTheAnswer(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	}
}

// A round where one member refuses with a reason and the next reads the
// POST and loses its answer must not send the POST again: the lost one may
// have been committed.
func TestHandoverRequestRuleALostPOSTAnswerIsNotSentAgain(t *testing.T) {
	for _, send := range []struct {
		name string
		do   func(c *handoverCluster) error
	}{
		{"judged", func(c *handoverCluster) error {
			return c.retryUnavailable(http.MethodPost, "/api/v1/x", map[string]any{}, 0, nil, 5*time.Second)
		}},
		{"setup", func(c *handoverCluster) error {
			return c.retrySetup(t.Logf, http.MethodPost, "/api/v1/x", map[string]any{}, 0, nil, 5*time.Second)
		}},
		{"api", func(c *handoverCluster) error {
			return c.apiWithin(http.MethodPost, "/api/v1/x", map[string]any{}, 0, nil, 5*time.Second)
		}},
	} {
		t.Run(send.name, func(t *testing.T) {
			refuser := newFakeMember(t, "refuser", refusing)
			loser := newFakeMember(t, "loser", losingTheAnswer(t))
			if err := send.do(fakeCluster(refuser, loser)); err == nil {
				t.Fatal("a POST whose answer was lost succeeded")
			}
			if n := loser.reads.Load(); n != 1 {
				t.Fatalf("the member that lost the POST's answer read it %d times, want 1", n)
			}
		})
	}
}

// A GET whose answer was lost is sent again: reading twice commits nothing.
func TestHandoverRequestRuleALostGETAnswerIsSentAgain(t *testing.T) {
	refuser := newFakeMember(t, "refuser", refusing)
	loser := newFakeMember(t, "loser", losingTheAnswer(t))
	_ = fakeCluster(refuser, loser).retryUnavailable(http.MethodGet, "/api/v1/x", nil, 0, nil, 3*time.Second)
	if n := loser.reads.Load(); n < 2 {
		t.Fatalf("the member that lost the GET's answer read it %d times, want it sent again", n)
	}
}
