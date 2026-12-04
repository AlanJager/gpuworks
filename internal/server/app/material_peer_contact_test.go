//go:build linux && dqlite

package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// Any HTTP answer from a peer counts, whatever its status; a peer that does
// not answer does not. Half of the other members must answer, and the check
// ends with its context however the peers behave.
func TestPeersAnswerCountsAnyHTTPAnswer(t *testing.T) {
	answer := func(status int) *httptest.Server {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != materialPeerContactPath {
				t.Errorf("asked %s", r.URL.Path)
			}
			w.WriteHeader(status)
		}))
		t.Cleanup(server.Close)
		return server
	}
	hang := make(chan struct{})
	hanging := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(hang); hanging.Close() })
	closed := httptest.NewTLSServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()

	clients := map[string]*http.Client{}
	member := func(id uint64, server *httptest.Server, url string) store.ClusterTransportMember {
		if server != nil {
			url = server.URL
			clients[url] = server.Client()
		} else {
			clients[url] = &http.Client{}
		}
		return store.ClusterTransportMember{ID: id, EnrollmentOrigin: url}
	}
	self := store.ClusterTransportMember{ID: 1, EnrollmentOrigin: "https://self.invalid"}
	notFound, unavailable := member(2, answer(http.StatusNotFound), ""), member(3, answer(http.StatusServiceUnavailable), "")
	down, silent := member(4, nil, closedURL), member(5, hanging, "")
	client := func(peer store.ClusterTransportMember) (*http.Client, error) {
		return clients[peer.EnrollmentOrigin], nil
	}
	for _, tc := range []struct {
		name    string
		members []store.ClusterTransportMember
		want    bool
	}{
		{"a 404 from one of two", []store.ClusterTransportMember{self, notFound, down}, true},
		{"a 503 from one of two", []store.ClusterTransportMember{self, unavailable, silent}, true},
		{"neither of two", []store.ClusterTransportMember{self, down, silent}, false},
		{"one of four is not half", []store.ClusterTransportMember{self, notFound, down, silent, member(6, nil, closedURL)}, false},
		{"two of four", []store.ClusterTransportMember{self, notFound, unavailable, down, silent}, true},
		{"alone", []store.ClusterTransportMember{self}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			started := time.Now()
			if got := askPeersForContact(ctx, tc.members, self.ID, client); got != tc.want {
				t.Fatalf("peers answered=%v, want %v", got, tc.want)
			}
			if took := time.Since(started); took > 5*time.Second {
				t.Fatalf("the check took %s past its context", took)
			}
		})
	}
}
