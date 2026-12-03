//go:build linux && dqlite

package app

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/proxyproto"
)

func leaderSaw(t *testing.T, m *forwardMember) *http.Request {
	t.Helper()
	select {
	case r := <-m.seen:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("the leader served nothing")
		return nil
	}
}

// Behind an HTTP-mode entry (Nginx, an L7 balancer) a request that lands on
// a member that does not lead reaches the leader with the client, the peer
// and the origin that member resolved under its own trust. The route's
// ReverseProxy.Rewrite drops the X-Forwarded-* headers, and the leader does
// not believe any forwarded header again.
func TestAForwardKeepsTheClientAnHTTPEntryNamed(t *testing.T) {
	c := newUnprobedForwardCluster(t, 1, 2)
	c.lead(2)
	follower, leader := c.members[1], c.members[2]
	follower.forward.trust, _ = auth.NewProxyTrust("127.0.0.1", nil)
	req, _ := http.NewRequest(http.MethodPost, follower.public.URL+"/api/v1/settings/x", strings.NewReader("{}"))
	req.Host = "gpuworks.internal:8800"
	req.Header.Set("X-Forwarded-For", "203.0.113.66, 198.51.100.7")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "console.example")
	req.Header.Set("X-Forwarded-Port", "8443")
	// What only a member may say is replaced, not passed on.
	req.Header.Set(memberForwardClientHeader, "192.0.2.66")
	req.Header.Set(memberForwardOriginHeader, "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Served-By") != "2" {
		t.Fatalf("forwarded answer = %d served-by %q", resp.StatusCode, resp.Header.Get("X-Served-By"))
	}
	r := leaderSaw(t, leader)
	// The leader's own trust lists the same peer and trusts this host: it
	// still decides nothing again.
	leaderTrust, _ := auth.NewProxyTrust("127.0.0.1", func() bool { return true })
	if got := leaderTrust.ClientAddr(r); got != "198.51.100.7" {
		t.Fatalf("leader ClientAddr = %s, want the client the follower resolved", got)
	}
	if got := auth.PeerAddr(r); got != "127.0.0.1" {
		t.Fatalf("leader PeerAddr = %s", got)
	}
	if got := leaderTrust.Origin(r); got != "https://console.example:8443" {
		t.Fatalf("leader Origin = %s, want the origin the browser addressed", got)
	}
	if leaderTrust.Peer(r) || r.Host != "gpuworks.internal:8800" || !strings.HasPrefix(r.RemoteAddr, "127.0.0.1:") {
		t.Fatalf("leader request: peer=%t host=%s remote=%s", leaderTrust.Peer(r), r.Host, r.RemoteAddr)
	}
	for _, name := range append([]string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"}, memberForwardHeaders...) {
		if v := r.Header.Get(name); v != "" {
			t.Fatalf("the leader's request carries %s: %q", name, v)
		}
	}
}

// Behind a TCP-mode entry the member that accepted the connection read the
// PROXY protocol header; the leader, which never sees that header, serves
// the request as from the client it named, with the entry as the peer.
func TestAForwardKeepsTheClientATCPEntryNamed(t *testing.T) {
	entryIP := testEntryAddress(t)
	c := newUnprobedForwardCluster(t, 1, 2)
	c.lead(2)
	follower, leader := c.members[1], c.members[2]
	follower.forward.trust, _ = auth.NewProxyTrust("", nil)
	raw, err := net.Listen("tcp", netip.AddrPortFrom(entryIP, 0).String())
	if err != nil {
		t.Fatal(err)
	}
	entries, err := proxyproto.ParseSources([]string{entryIP.String()})
	if err != nil {
		t.Fatal(err)
	}
	public := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		follower.forward.wrap(http.NotFoundHandler()).ServeHTTP(w, withArrival(r))
	}))
	public.Listener = proxyproto.NewListener(raw, proxyproto.Config{Sources: entries})
	public.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context { return withProxyConn(ctx, c) }
	public.Start()
	defer public.Close()
	entry := startTCPEntry(t, raw.Addr().String(), entryIP)
	entry.names("198.51.100.20")
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Get(entry.url() + "/api/v1/nodes")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Served-By") != "2" {
		t.Fatalf("forwarded answer = %d served-by %q", resp.StatusCode, resp.Header.Get("X-Served-By"))
	}
	r := leaderSaw(t, leader)
	var leaderTrust *auth.ProxyTrust
	if host, _, _ := net.SplitHostPort(r.RemoteAddr); host != "198.51.100.20" || leaderTrust.ClientAddr(r) != "198.51.100.20" {
		t.Fatalf("leader remote %s client %s, want the client the header named", r.RemoteAddr, leaderTrust.ClientAddr(r))
	}
	if got := auth.PeerAddr(r); got != entryIP.String() {
		t.Fatalf("leader PeerAddr = %s, want the entry %s", got, entryIP)
	}
}
