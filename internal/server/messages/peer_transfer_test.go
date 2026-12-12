package messages

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
		// The source's send refusal carries its own code for a failure of
		// its copy (GWKS-1060); its fallback is the server's.
		{"source read refusal", fmt.Errorf("send peer model archive: %w", NewProductError(proto.ErrorPeerSourceReadFailed, "stream model archive: open model.safetensors: no such file or directory", nil)), ErrorPeerSourceReadFailed},
		{"source has no copy refusal", fmt.Errorf("send peer image archive: %w", NewProductError(proto.ErrorPeerSourceUnavailable, "docker save: exit status 1", nil)), ErrorPeerSourceUnavailable},
		{"source fallback refusal", fmt.Errorf("send peer model archive: %w", NewProductError(proto.ErrorPeerTransferFailed, "target rejected model archive", nil)), ErrorPeerTransferFailed},
		{"target load refusal", fmt.Errorf("listen: %w", NewProductError(proto.ErrorArchiveLoad, "load failed", nil)), proto.ErrorArchiveLoad},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := PeerTransferFailureCode(c.err); got != c.want {
				t.Fatalf("PeerTransferFailureCode(%v) = %q, want %q", c.err, got, c.want)
			}
		})
	}
}

// The codes a peer copy's source gives are the wire strings the console and
// the API reference name, each with en and zh text; the one whose text shows
// the source's error takes it as {{reason}} (GWKS-1060).
//
// go test ./internal/server/messages -run '^TestPeerSourceCodesHaveTextInBothLocales$' -count=1
func TestPeerSourceCodesHaveTextInBothLocales(t *testing.T) {
	if ErrorPeerSourceUnavailable != "PEER_SOURCE_UNAVAILABLE" || ErrorPeerSourceReadFailed != "PEER_SOURCE_READ_FAILED" {
		t.Fatalf("wire strings changed: %q %q", ErrorPeerSourceUnavailable, ErrorPeerSourceReadFailed)
	}
	for _, code := range []string{ErrorPeerSourceUnavailable, ErrorPeerSourceReadFailed} {
		if !proto.IsPeerSourceErrorCode(code) {
			t.Errorf("%s is not a source code", code)
		}
	}
	if proto.IsPeerSourceErrorCode(ErrorPeerSourceDisconnected) || proto.IsPeerSourceErrorCode(ErrorPeerTransferFailed) || proto.IsPeerSourceErrorCode("") {
		t.Error("a code the source does not give for its own copy counts as one")
	}
	for _, locale := range []string{"en", "zh"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "ui", "src", "i18n", "locales", locale, "common.json"))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			APIError map[string]string `json:"apiError"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		for _, code := range []string{ErrorPeerSourceUnavailable, ErrorPeerSourceReadFailed} {
			if strings.TrimSpace(doc.APIError[code]) == "" {
				t.Errorf("%s common.json has no apiError.%s", locale, code)
			}
		}
		if !strings.Contains(doc.APIError[ErrorPeerSourceReadFailed], "{{reason}}") {
			t.Errorf("%s apiError.%s does not show the source's error", locale, ErrorPeerSourceReadFailed)
		}
	}
}
