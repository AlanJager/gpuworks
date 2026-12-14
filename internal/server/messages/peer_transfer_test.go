package messages

import (
	"errors"
	"fmt"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

// The code a failed peer copy records for the error it returned: its own
// peer outcome when it carries one, the target's code when its refusal
// carries one, PEER_TRANSFER_FAILED otherwise, never empty (GWKS-1016,
// GWKS-1048).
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
		// The target's listen refusal carries its own peer code (GWKS-1048).
		{"target storage refusal", fmt.Errorf("start target model receiver: %w", NewProductError(proto.ErrorPeerTargetStorageUnavailable, "the target storage is not ready on this node", nil)), proto.ErrorPeerTargetStorageUnavailable},
		{"target disk refusal", fmt.Errorf("listen: %w", NewProductError(proto.ErrorPeerTargetDiskFull, "insufficient disk space", nil)), proto.ErrorPeerTargetDiskFull},
		{"target runtime refusal", fmt.Errorf("listen: %w", NewProductError(proto.ErrorPeerTargetUnsupported, "runtime udocker does not support direct image save/load", nil)), proto.ErrorPeerTargetUnsupported},
		{"target size refusal", fmt.Errorf("listen: %w", NewProductError(proto.ErrorPeerArchiveTooLarge, "too large", nil)), proto.ErrorPeerArchiveTooLarge},
		{"target load refusal", fmt.Errorf("listen: %w", NewProductError(proto.ErrorArchiveLoad, "load failed", nil)), proto.ErrorArchiveLoad},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := PeerTransferFailureCode(c.err); got != c.want {
				t.Fatalf("PeerTransferFailureCode(%v) = %q, want %q", c.err, got, c.want)
			}
		})
	}
}
