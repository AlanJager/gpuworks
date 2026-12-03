package auth

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A connection a TCP entry relayed with a PROXY protocol header is named by
// the header's client; same-host trust is decided by the socket, and a
// relayed connection never has it, whatever the header or the entry's
// address says.
func TestARelayedConnectionIsTheClientsAndNeverThisHosts(t *testing.T) {
	exposed, _ := NewProxyTrust("192.0.2.30", func() bool { return true })
	relayed := func(client, entry, local, xff string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		r.RemoteAddr = client
		local4, err := net.ResolveTCPAddr("tcp", local)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.WithValue(r.Context(), http.LocalAddrContextKey, local4)
		r = r.WithContext(WithRelayedPeer(ctx, entry))
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
			r.Header.Set("X-Forwarded-Proto", "https")
		}
		return r
	}
	for _, tc := range []struct {
		name, client, entry, local string
	}{
		{"a header that claims loopback", "127.0.0.1:40000", "192.0.2.21:50000", "192.0.2.1:8800"},
		{"a header that claims this host's address", "192.0.2.1:40000", "192.0.2.21:50000", "192.0.2.1:8800"},
		// HAProxy on this host connects from this host's address.
		{"an entry on this host", "198.51.100.7:40000", "192.0.2.1:50000", "192.0.2.1:8800"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := relayed(tc.client, tc.entry, tc.local, "203.0.113.66")
			if exposed.Peer(r) {
				t.Fatal("a relayed connection was trusted as one from this host")
			}
			host, _, _ := net.SplitHostPort(tc.client)
			if got := exposed.ClientAddr(r); got != host {
				t.Fatalf("ClientAddr = %s, want the header's client %s (its X-Forwarded-For is the client's own)", got, host)
			}
			entry, _, _ := net.SplitHostPort(tc.entry)
			if got := PeerAddr(r); got != entry {
				t.Fatalf("PeerAddr = %s, want the entry %s", got, entry)
			}
			if got := exposed.Origin(r); got != "http://example.com" {
				t.Fatalf("Origin = %s, forwarded headers believed", got)
			}
		})
	}
	// A header naming a listed proxy (Nginx in front of HAProxy) lets that
	// proxy's X-Forwarded-For name the client, as on a direct connection.
	r := relayed("192.0.2.30:40000", "192.0.2.21:50000", "192.0.2.1:8800", "203.0.113.66")
	if !exposed.Peer(r) || exposed.ClientAddr(r) != "203.0.113.66" || exposed.Origin(r) != "https://example.com" || PeerAddr(r) != "192.0.2.21" {
		t.Fatalf("chained entry: peer=%t client=%s origin=%s peer_addr=%s", exposed.Peer(r), exposed.ClientAddr(r), exposed.Origin(r), PeerAddr(r))
	}
}

// A request another member forwarded keeps what that member resolved: the
// leader's own list, and anything the request carries, decide nothing.
func TestAForwardedRequestKeepsWhatTheMemberResolved(t *testing.T) {
	trust, _ := NewProxyTrust("192.0.2.0/24", func() bool { return true })
	forwarded := func(remote, client, peer, origin string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/settings", nil)
		r.Host = "console.example"
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", "203.0.113.99")
		r.Header.Set("X-Forwarded-Port", "8443")
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.0.2.5"), Port: 9002}))
		return r.WithContext(WithForwardedClient(r.Context(), client, peer, origin))
	}
	r := forwarded("192.0.2.40:41000", "198.51.100.7", "192.0.2.40", "https://console.example")
	if trust.Peer(r) {
		t.Fatal("a forwarded request was trusted again")
	}
	if got := trust.ClientAddr(r); got != "198.51.100.7" {
		t.Fatalf("ClientAddr = %s", got)
	}
	if got := PeerAddr(r); got != "192.0.2.40" {
		t.Fatalf("PeerAddr = %s", got)
	}
	if got := trust.Origin(r); got != "https://console.example" {
		t.Fatalf("Origin = %s", got)
	}
	var nobody *ProxyTrust
	if got := nobody.ClientAddr(r); got != "198.51.100.7" {
		t.Fatalf("nil trust ClientAddr = %s", got)
	}
	// A relayed agent session names only its address: that is the client,
	// and the origin is the request's own, with no forwarded header believed.
	r = forwarded("198.51.100.8:0", "", "", "")
	if got := trust.ClientAddr(r); got != "198.51.100.8" {
		t.Fatalf("relay ClientAddr = %s", got)
	}
	if got := PeerAddr(r); got != "198.51.100.8" {
		t.Fatalf("relay PeerAddr = %s", got)
	}
	if got := trust.Origin(r); got != "http://console.example" {
		t.Fatalf("relay Origin = %s", got)
	}
}
