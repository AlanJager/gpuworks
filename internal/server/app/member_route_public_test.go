//go:build linux && dqlite

package app

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// The member route's own paths are not public. On a member's public
// listener a /_member/ path is not found and is not forwarded: a client
// cannot reach the leader's member route through another member, where it
// would be answered as that member.
func TestMemberRoutePathsAreNotPublic(t *testing.T) {
	c := newForwardCluster(t, 1, 2, 3)
	var asked atomic.Int64
	for _, m := range c.members {
		m.forward.answers = func(string) MemberAnswerer {
			return func(context.Context, []byte) ([]byte, error) { asked.Add(1); return []byte("answered"), nil }
		}
	}
	c.lead(1)
	for len(c.members[1].seen) > 0 {
		<-c.members[1].seen
	}
	for _, m := range []*forwardMember{c.members[1], c.members[3]} {
		for _, request := range []struct{ method, path string }{
			{http.MethodPost, memberAskPrefix + "fake"},
			{http.MethodGet, memberRoutePrefix + "anything"},
		} {
			req, err := http.NewRequest(request.method, m.public.URL+request.path, strings.NewReader("x"))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("%s %s on member %d's public listener = %d; want 404", request.method, request.path, m.id, resp.StatusCode)
			}
		}
	}
	if asked.Load() != 0 || len(c.members[1].seen) != 0 {
		t.Fatalf("a member route path on a public listener reached a module (%d answers) or the leader", asked.Load())
	}
}
