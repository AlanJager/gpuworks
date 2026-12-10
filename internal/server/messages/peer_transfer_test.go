package messages

import (
	"errors"
	"fmt"
	"testing"
)

// The code a failed peer copy records for the error it returned: its own
// peer outcome when it carries one, PEER_TRANSFER_FAILED otherwise, never
// empty (GWKS-1016).
//
// go test ./internal/server/messages -run '^TestPeerTransferFailureCode$' -count=1
func TestPeerTransferFailureCode(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"no error", nil, ""},
		{"source session ended", fmt.Errorf("send: %w", PeerSourceDisconnected(errors.New("node session closed: a"))), ErrorPeerSourceDisconnected},
		{"direct dial failed", fmt.Errorf("send: %w", PeerDirectConnectFailed("i/o timeout")), ErrorPeerDirectConnectFailed},
		{"source unavailable", PeerSourceUnavailable("selected source is no longer available"), ErrorPeerSourceUnavailable},
		{"target offline", PeerTargetOffline(), ErrorNodeOffline},
		{"no shared storage-sync network", NoStoragePath("a", "b"), ErrorPeerSourceUnavailable},
		{"an agent refusal's own code", fmt.Errorf("listen: %w", NewProductError("STORAGE_REMOUNTING", "storage is remounting", nil)), ErrorPeerTransferFailed},
		{"plain error", errors.New("target reset"), ErrorPeerTransferFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := PeerTransferFailureCode(c.err); got != c.want {
				t.Fatalf("PeerTransferFailureCode(%v) = %q, want %q", c.err, got, c.want)
			}
		})
	}
}
