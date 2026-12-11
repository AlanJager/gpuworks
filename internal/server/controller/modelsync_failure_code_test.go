package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A peer sync the hub ended with an outcome code parks the row with that code
// and the hub's text as its fallback; a failure without one parks it with
// PEER_TRANSFER_FAILED and the text (GWKS-859, GWKS-909, GWKS-1016).
//
// go test ./internal/server/controller -run '^TestFailedPeerSyncRecordsTheCopysOutcomeCode$' -count=1
func TestFailedPeerSyncRecordsTheCopysOutcomeCode(t *testing.T) {
	for _, tc := range []struct {
		name, code, message string
		err                 error
	}{
		{name: "source session ended", code: messages.ErrorPeerSourceDisconnected, message: "send peer model archive: node session closed: src",
			err: fmt.Errorf("send peer model archive: %w", messages.PeerSourceDisconnected(errors.New("node session closed: src")))},
		{name: "direct dial failed", code: messages.ErrorPeerDirectConnectFailed, message: "send peer model archive: direct peer connection failed: i/o timeout",
			err: fmt.Errorf("send peer model archive: %w", messages.PeerDirectConnectFailed("i/o timeout"))},
		{name: "source gone between relay-busy retries", code: messages.ErrorPeerSourceUnavailable, message: "selected source is no longer available",
			err: messages.PeerSourceUnavailable("selected source is no longer available")},
		{name: "no shared storage-sync network on retry", code: messages.ErrorPeerSourceUnavailable, message: "src and dst share no network that may carry storage sync",
			err: messages.NewProductError(messages.ErrorNoStoragePath, "src and dst share no network that may carry storage sync", map[string]any{"source": "src", "target": "dst"})},
		{name: "target offline between relay-busy retries", code: messages.ErrorNodeOffline, message: "target node is offline",
			err: messages.PeerTargetOffline()},
		{name: "unexpected", code: messages.ErrorPeerTransferFailed, message: "send peer model archive: target reset",
			err: errors.New("send peer model archive: target reset")},
		{name: "refusal with a code of its own", code: messages.ErrorPeerTransferFailed, message: "send peer model archive: storage is remounting",
			err: fmt.Errorf("send peer model archive: %w", messages.NewProductError("STORAGE_REMOUNTING", "storage is remounting", nil))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, model, src, dst, _ := setupModelSyncController(t)
			const transfer = "peer-failure-code"
			if err := st.BeginModelSync(store.FileRef{ModelID: model.ID, NodeID: dst.ID}, src.ID, transfer, 12); err != nil {
				t.Fatal(err)
			}
			mf, err := st.ModelFileByModelNode(model.ID, dst.ID)
			if err != nil {
				t.Fatal(err)
			}
			c := New(st, &modelSyncHub{copyErr: tc.err}, nil)
			key := store.ModelFileKey(mf.ID)
			run := &modelSyncRun{transferID: transfer, cancel: func() {}}
			c.syncs.register(key, run)
			c.runModelSync(context.Background(), key, run, peerSource{node: src, path: "/models/Qwen3", sizeBytes: 12}, dst, mf, netplan.StoragePath{})
			got, err := st.ModelFileByModelNode(model.ID, dst.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != "download_required" || got.TransferErrorCode != tc.code || got.Message != tc.message {
				t.Fatalf("row = state %q code %q message %q, want download_required %q %q", got.State, got.TransferErrorCode, got.Message, tc.code, tc.message)
			}
		})
	}
}
