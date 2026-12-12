package hub

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// peerSessions connects source and target sessions to h. The target answers
// a receiver request with an endpoint; the source answers a send as sendFn
// says, and its session ends instead when sendFn is nil, the way a source
// agent that stops, hangs past its heartbeat or loses the network does.
func peerSessions(t *testing.T, h *Hub, source, target *store.Node, listen string, sendFn func() rpcResponse) {
	t.Helper()
	for _, node := range []*store.Node{source, target} {
		s := newSession(h, nil, nil)
		s.NodeUUID = node.UUID
		isSource := node == source
		s.sendFn = func(_ string, id uint64, value any) error {
			request := value.(rpcRequest)
			response := rpcResponse{Result: json.RawMessage(`{}`)}
			switch {
			case request.Method == listen:
				response.Result = json.RawMessage(`{"endpoints":["192.0.2.2:12001"],"fingerprint":"fixture-fingerprint"}`)
			case isSource && sendFn == nil:
				go s.End(retireSessionClosed)
				return nil
			case isSource:
				response = sendFn()
			}
			body, _ := json.Marshal(response)
			s.dispatchRPCResp(proto.Envelope{T: proto.TRPCResp, ID: id, D: body})
			return nil
		}
		h.sessions[node.UUID] = s
	}
}

// A model copy whose source's session ends while it sends fails with the
// outcome code a model row records, and the session error as its fallback
// (GWKS-859, GWKS-909).
//
// go test ./internal/server/hub -run '^TestModelCopyFromASourceWhoseSessionEndsCarriesItsCode$' -count=1
func TestModelCopyFromASourceWhoseSessionEndsCarriesItsCode(t *testing.T) {
	h, _, source, target := imageStallFixture(t, "model_source_session_ends")
	peerSessions(t, h, source, target, proto.RPCModelSyncListen, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := h.CopyModelPath(ctx, proto.ModelSyncCopyRequest{TransferID: "transfer", Key: "1", SourceNodeUUID: source.UUID, SourcePath: "/models/m", TargetNodeUUID: target.UUID, TargetPath: "m"})
	if err == nil {
		t.Fatal("a copy whose source went away succeeded")
	}
	if code := messages.PeerTransferFailureCode(err); code != messages.ErrorPeerSourceDisconnected {
		t.Fatalf("code = %q for %v, want %s", code, err, messages.ErrorPeerSourceDisconnected)
	}
	if want := "send peer model archive: node session closed: " + source.UUID; err.Error() != want {
		t.Fatalf("fallback = %q, want %q", err.Error(), want)
	}
}

// A model copy whose source could not dial the target and was not relayed
// carries the direct connection code, as an image copy does, with the dial
// error kept as its reason.
//
// go test ./internal/server/hub -run '^TestModelCopyWhoseDirectDialFailedCarriesItsCode$' -count=1
func TestModelCopyWhoseDirectDialFailedCarriesItsCode(t *testing.T) {
	h, _, source, target := imageStallFixture(t, "model_direct_dial_failed")
	peerSessions(t, h, source, target, proto.RPCModelSyncListen, func() rpcResponse {
		return rpcResponse{Result: json.RawMessage(`{"direct_dial_error":"dial tcp 192.0.2.2:12001: i/o timeout"}`)}
	})
	_, err := h.CopyModelPath(context.Background(), proto.ModelSyncCopyRequest{TransferID: "transfer", Key: "1", SourceNodeUUID: source.UUID, SourcePath: "/models/m", TargetNodeUUID: target.UUID, TargetPath: "m"})
	if code := messages.PeerTransferFailureCode(err); code != messages.ErrorPeerDirectConnectFailed {
		t.Fatalf("code = %q for %v, want %s", code, err, messages.ErrorPeerDirectConnectFailed)
	}
	if !strings.Contains(err.Error(), "direct peer connection failed: dial tcp 192.0.2.2:12001: i/o timeout") {
		t.Fatalf("fallback lost the dial error: %v", err)
	}
}

// A refusal the source's agent answers with a code of its own is not a peer
// transfer outcome, and the refusal's code does not reach the copy's error
// (a known gap): the copy records the fallback, with the refusal as its
// message.
//
// go test ./internal/server/hub -run '^TestModelCopyRefusedByTheSourceAgentRecordsTheFallbackCode$' -count=1
func TestModelCopyRefusedByTheSourceAgentRecordsTheFallbackCode(t *testing.T) {
	h, _, source, target := imageStallFixture(t, "model_source_refused")
	peerSessions(t, h, source, target, proto.RPCModelSyncListen, func() rpcResponse {
		return rpcResponse{Error: "storage is remounting", Code: proto.ErrorStorageRemounting}
	})
	_, err := h.CopyModelPath(context.Background(), proto.ModelSyncCopyRequest{TransferID: "transfer", Key: "1", SourceNodeUUID: source.UUID, SourcePath: "/models/m", TargetNodeUUID: target.UUID, TargetPath: "m"})
	if err == nil {
		t.Fatal("a refused copy succeeded")
	}
	if code := messages.PeerTransferFailureCode(err); code != messages.ErrorPeerTransferFailed {
		t.Fatalf("code = %q for %v, want %s", code, err, messages.ErrorPeerTransferFailed)
	}
}

// An image copy whose source's session ends while it sends is failed with the
// same code (GWKS-859 asked for the image side to be checked too).
//
// go test ./internal/server/hub -run '^TestImageCopyFromASourceWhoseSessionEndsFailsWithItsCode$' -count=1
func TestImageCopyFromASourceWhoseSessionEndsFailsWithItsCode(t *testing.T) {
	h, image, source, target := imageStallFixture(t, "image_source_session_ends")
	h.SetNetworks(imageEpochNetworks{})
	if _, err := h.store.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: source.ID, State: store.ImageStatePresent, SizeBytes: 42}); err != nil {
		t.Fatal(err)
	}
	peerSessions(t, h, source, target, proto.RPCImageSyncListen, nil)
	if _, err := h.SyncImageFromRate(context.Background(), image.ID, target.UUID, source.UUID, 0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool {
		row, err := h.store.ImageNode(image.ID, target.ID)
		return err == nil && row.State == store.ImageStateFailed
	}, "failed copy")
	row, err := h.store.ImageNode(image.ID, target.ID)
	if err != nil || row.TransferErrorCode != messages.ErrorPeerSourceDisconnected || !strings.Contains(row.Message, "node session closed: "+source.UUID) {
		t.Fatalf("row = %+v err=%v, want the source disconnection code and the session error", row, err)
	}
}

// A send the source refuses because of its own copy carries the source's
// code to the copy's error, with the source's text as its fallback
// (GWKS-1060): a model the source no longer holds whole, and a file that
// stopped reading once the send was under way.
//
// go test ./internal/server/hub -run '^TestModelCopyRefusedForTheSourcesOwnCopyCarriesItsCode$' -count=1
func TestModelCopyRefusedForTheSourcesOwnCopyCarriesItsCode(t *testing.T) {
	for code, text := range map[string]string{
		proto.ErrorPeerSourceUnavailable: "lstat /models/m: no such file or directory",
		proto.ErrorPeerSourceReadFailed:  "stream model archive: open /models/m/model-2.safetensors: no such file or directory",
	} {
		t.Run(code, func(t *testing.T) {
			h, _, source, target := imageStallFixture(t, "model_source_copy_"+strings.ToLower(code))
			peerSessions(t, h, source, target, proto.RPCModelSyncListen, func() rpcResponse {
				return rpcResponse{Error: text, Code: code, Params: map[string]any{"reason": text}}
			})
			_, err := h.CopyModelPath(context.Background(), proto.ModelSyncCopyRequest{TransferID: "transfer", Key: "1", SourceNodeUUID: source.UUID, SourcePath: "/models/m", TargetNodeUUID: target.UUID, TargetPath: "m"})
			if err == nil {
				t.Fatal("a refused copy succeeded")
			}
			if got := messages.PeerTransferFailureCode(err); got != code {
				t.Fatalf("code = %q for %v, want %s", got, err, code)
			}
			if !strings.Contains(err.Error(), text) {
				t.Fatalf("fallback %q lost the source's text %q", err.Error(), text)
			}
		})
	}
}

// An image copy whose source could not save the image fails with the
// source's code and its error as the reason (GWKS-1060).
//
// go test ./internal/server/hub -run '^TestImageCopyRefusedForTheSourcesOwnCopyFailsWithItsCode$' -count=1
func TestImageCopyRefusedForTheSourcesOwnCopyFailsWithItsCode(t *testing.T) {
	for code, text := range map[string]string{
		proto.ErrorPeerSourceUnavailable: "stream model archive: docker save: exit status 1",
		proto.ErrorPeerSourceReadFailed:  "stream model archive: docker save: write: input/output error",
	} {
		t.Run(code, func(t *testing.T) {
			h, image, source, target := imageStallFixture(t, "image_source_copy_"+strings.ToLower(code))
			h.SetNetworks(imageEpochNetworks{})
			if _, err := h.store.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: source.ID, State: store.ImageStatePresent, SizeBytes: 42}); err != nil {
				t.Fatal(err)
			}
			peerSessions(t, h, source, target, proto.RPCImageSyncListen, func() rpcResponse {
				return rpcResponse{Error: text, Code: code, Params: map[string]any{"reason": text}}
			})
			if _, err := h.SyncImageFromRate(context.Background(), image.ID, target.UUID, source.UUID, 0); err != nil {
				t.Fatal(err)
			}
			waitFor(t, 3*time.Second, func() bool {
				row, err := h.store.ImageNode(image.ID, target.ID)
				return err == nil && row.State == store.ImageStateFailed
			}, "failed copy")
			row, err := h.store.ImageNode(image.ID, target.ID)
			if err != nil || row.TransferErrorCode != code || !strings.Contains(row.Message, text) {
				t.Fatalf("row = %+v err=%v, want %s and the source's error", row, err, code)
			}
		})
	}
}
