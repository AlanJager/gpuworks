package hub

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// modelCopyUnderTest is one peer model copy through the hub's own
// CopyModelPath code, with agents that answer as real ones do: the target
// answers its listen with an endpoint, and the source's send stays out until
// the test answers it, the way a send does while the archive is on its way.
type modelCopyUnderTest struct {
	t        *testing.T
	h        *Hub
	file     *store.ModelFile
	key      string
	req      proto.ModelSyncCopyRequest
	source   *Session
	sendID   atomic.Uint64
	sending  chan struct{}
	cancel   context.CancelFunc
	result   chan error
	relays   atomic.Int64
	relay    archiveRelay
	sendOnce sync.Once
}

const copyTransfer = "attempt-1"

func startModelCopy(t *testing.T, name string, relay func(*modelCopyUnderTest) archiveRelay) *modelCopyUnderTest {
	t.Helper()
	h, _, source, target := imageStallFixture(t, name)
	model, err := h.store.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-8B", Revision: "main", Name: "Qwen3"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: target.ID, Path: "huggingface/Qwen3", State: proto.MFPending, Acquisition: proto.ModelAcquireAuto}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.BeginModelSync(store.FileRef{ModelID: model.ID, NodeID: target.ID}, source.ID, copyTransfer, 12); err != nil {
		t.Fatal(err)
	}
	file, err := h.store.ModelFileByModelNode(model.ID, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	c := &modelCopyUnderTest{t: t, h: h, file: file, key: store.ModelFileKey(file.ID), sending: make(chan struct{}), result: make(chan error, 1)}
	c.req = proto.ModelSyncCopyRequest{TransferID: copyTransfer, Key: c.key, SourceNodeUUID: source.UUID, SourcePath: "/models/Qwen3", TargetNodeUUID: target.UUID, TargetPath: "huggingface/Qwen3", AllowRelay: relay != nil}
	for _, node := range []*store.Node{source, target} {
		s := newSession(h, nil, nil)
		s.NodeUUID = node.UUID
		isSource := node == source
		s.sendFn = func(_ string, id uint64, value any) error {
			request := value.(rpcRequest)
			if isSource && request.Method == proto.RPCModelSyncSend {
				c.sendID.Store(id)
				c.sendOnce.Do(func() { close(c.sending) })
				return nil
			}
			response := rpcResponse{Result: json.RawMessage(`{}`)}
			if request.Method == proto.RPCModelSyncListen {
				response.Result = json.RawMessage(`{"endpoints":["192.0.2.2:12001"],"fingerprint":"fixture-fingerprint"}`)
			}
			body, _ := json.Marshal(response)
			s.dispatchRPCResp(proto.Envelope{T: proto.TRPCResp, ID: id, D: body})
			return nil
		}
		h.sessions[node.UUID] = s
		if isSource {
			c.source = s
		}
	}
	if relay != nil {
		c.relay = relay(c)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	t.Cleanup(cancel)
	go func() {
		_, err := h.copyModelPath(ctx, c.req, c.relay)
		c.result <- err
	}()
	select {
	case <-c.sending:
	case <-time.After(3 * time.Second):
		t.Fatal("the send was not asked of the source")
	}
	return c
}

// targetReports applies the target's failure report of the attempt.
func (c *modelCopyUnderTest) targetReports(code, text string) {
	c.t.Helper()
	if err := c.h.store.UpdateModelFileStatus(c.file.NodeID, proto.ModelFileStatus{Key: c.key, State: proto.MFFailed, TransferID: copyTransfer, Acquisition: proto.ModelAcquirePeer, Message: text, TransferErrorCode: code}); err != nil {
		c.t.Fatal(err)
	}
}

// controllerCancels is what the controller does when the target's terminal
// report reaches it: it cancels the copy at once. The hub call returns the
// context's error.
func (c *modelCopyUnderTest) controllerCancels() {
	c.t.Helper()
	c.cancel()
	select {
	case err := <-c.result:
		if !errors.Is(err, context.Canceled) {
			c.t.Fatalf("a cancelled copy returned %v, want the context's error", err)
		}
	case <-time.After(3 * time.Second):
		c.t.Fatal("a cancelled copy did not return at once")
	}
}

// sourceAnswers delivers the source's answer to the send.
func (c *modelCopyUnderTest) sourceAnswers(response rpcResponse) {
	body, _ := json.Marshal(response)
	c.source.dispatchRPCResp(proto.Envelope{T: proto.TRPCResp, ID: c.sendID.Load(), D: body})
}

func refused(code, text string) rpcResponse {
	return rpcResponse{Error: text, Code: code, Params: map[string]any{"reason": text}}
}

// tailEnded waits until the wait for the source's answer is over: the call's
// entry is gone from the session.
func (c *modelCopyUnderTest) tailEnded() {
	c.t.Helper()
	waitFor(c.t, 3*time.Second, func() bool {
		c.source.pendMu.Lock()
		defer c.source.pendMu.Unlock()
		_, waiting := c.source.pending[c.sendID.Load()]
		return !waiting
	}, "the wait for the source's answer to end")
	// The write, if any, is made before the tail's goroutine returns; the
	// hub waits for that goroutine with its session work.
	done := make(chan struct{})
	go func() { c.h.waitSessionWork(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		c.t.Fatal("the tail did not return")
	}
}

func (c *modelCopyUnderTest) row() *store.ModelFile {
	c.t.Helper()
	got, err := c.h.store.ModelFileByID(c.file.ID)
	if err != nil {
		c.t.Fatal(err)
	}
	return got
}

func (c *modelCopyUnderTest) wantRow(state, code, message string) {
	c.t.Helper()
	if got := c.row(); got.State != state || got.TransferErrorCode != code || got.Message != message {
		c.t.Fatalf("row = state %q code %q message %q, want %q %q %q", got.State, got.TransferErrorCode, got.Message, state, code, message)
	}
}

const (
	sourceReadText = "stream model archive: open /models/Qwen3/model-2.safetensors: no such file or directory"
	sourceAccount  = "send peer model archive: " + sourceReadText
	stoppedText    = "the archive stopped arriving"
)

// A model copy whose source could not read its own copy ends
// download_required with the source's code and reason in either order of the
// source's refusal and the target's report that the archive stopped arriving
// (ADR 0127 decision 5, GWKS-1060). Target first, the controller cancels the
// copy at once and the hub's bounded wait for the source's answer records it.
//
// go test ./internal/server/hub -run '^TestAModelCopyEndsWithTheSourcesAccountInEitherOrder$' -count=1
func TestAModelCopyEndsWithTheSourcesAccountInEitherOrder(t *testing.T) {
	for _, code := range []string{proto.ErrorPeerSourceReadFailed, proto.ErrorPeerSourceUnavailable} {
		t.Run("source first, "+code, func(t *testing.T) {
			c := startModelCopy(t, "model_source_first_"+code, nil)
			c.sourceAnswers(refused(code, sourceReadText))
			err := <-c.result
			if err == nil || err.Error() != sourceAccount || messages.PeerTransferFailureCode(err) != code {
				t.Fatalf("copy returned %v (code %q), want %q with %s", err, messages.PeerTransferFailureCode(err), sourceAccount, code)
			}
			// The controller's ending of a copy that returned an error.
			if err := c.h.store.SetModelSyncDownloadRequiredCode(store.FileRef{ModelID: c.file.ModelID, StorageID: c.file.StorageID, NodeID: c.file.NodeID}, copyTransfer, err.Error(), messages.PeerTransferFailureCode(err)); err != nil {
				t.Fatal(err)
			}
			c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
			c.wantRow(proto.MFDownloadRequired, code, sourceAccount)
		})
		for _, reported := range []string{proto.ErrorPeerReceiveInterrupted, proto.ErrorPeerTransferFailed} {
			t.Run("target first ("+reported+"), "+code, func(t *testing.T) {
				c := startModelCopy(t, "model_target_first_"+reported+code, nil)
				c.targetReports(reported, stoppedText)
				c.controllerCancels()
				c.wantRow(proto.MFFailed, reported, stoppedText)
				c.sourceAnswers(refused(code, sourceReadText))
				c.tailEnded()
				c.wantRow(proto.MFDownloadRequired, code, sourceAccount)
			})
		}
	}
}

// The wait for the source's answer writes the source's account and nothing
// else, and only onto the attempt its target left failed without a cause.
//
// go test ./internal/server/hub -run '^TestTheWaitForTheSourcesAnswerWritesNothingElse$' -count=1
func TestTheWaitForTheSourcesAnswerWritesNothingElse(t *testing.T) {
	t.Run("the target knows its own cause", func(t *testing.T) {
		c := startModelCopy(t, "tail_target_cause", nil)
		c.targetReports(proto.ErrorPeerTargetDiskFull, "no space left on device")
		c.controllerCancels()
		c.sourceAnswers(refused(proto.ErrorPeerSourceReadFailed, sourceReadText))
		c.tailEnded()
		c.wantRow(proto.MFFailed, proto.ErrorPeerTargetDiskFull, "no space left on device")
	})
	t.Run("the source could not dial and the relay is busy", func(t *testing.T) {
		// The hub's own relay path, with a relay that has no capacity: a
		// copy still running would park the row as waiting
		// (MarkModelSyncWaiting accepts a failed row).
		c := startModelCopy(t, "tail_relay_busy", func(c *modelCopyUnderTest) archiveRelay {
			return func(context.Context, string, string, any) (json.RawMessage, error) {
				c.relays.Add(1)
				return nil, messages.PeerRelayBusy()
			}
		})
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		c.sourceAnswers(rpcResponse{Result: json.RawMessage(`{"direct_dial_error":"dial tcp 192.0.2.2:12001: i/o timeout"}`)})
		c.tailEnded()
		if n := c.relays.Load(); n != 0 {
			t.Fatalf("the relay was asked %d time(s) after the copy was cancelled", n)
		}
		c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
	})
	t.Run("the source's storage is remounting", func(t *testing.T) {
		c := startModelCopy(t, "tail_remount", nil)
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		c.sourceAnswers(rpcResponse{Error: "the storage mounted on /mnt/share is being remounted; try again", Code: proto.ErrorStorageRemounting})
		c.tailEnded()
		c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
	})
	t.Run("the source's fallback", func(t *testing.T) {
		c := startModelCopy(t, "tail_fallback", nil)
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		c.sourceAnswers(refused(proto.ErrorPeerTransferFailed, "write tcp: broken pipe"))
		c.tailEnded()
		c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
	})
	t.Run("a late success", func(t *testing.T) {
		c := startModelCopy(t, "tail_success", nil)
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		c.sourceAnswers(rpcResponse{Result: json.RawMessage(`{"bytes":12,"sha256":"` + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" + `"}`)})
		c.tailEnded()
		c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
	})
	t.Run("a new attempt owns the row", func(t *testing.T) {
		c := startModelCopy(t, "tail_new_attempt", nil)
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		// An operator retries: the row is syncing under another transfer id.
		if err := c.h.store.BeginModelSync(store.FileRef{ModelID: c.file.ModelID, StorageID: c.file.StorageID, NodeID: c.file.NodeID}, c.file.TransferSourceNodeID, "attempt-2", 12); err != nil {
			t.Fatal(err)
		}
		c.sourceAnswers(refused(proto.ErrorPeerSourceReadFailed, sourceReadText))
		c.tailEnded()
		if got := c.row(); got.State != proto.MFSyncing || got.TransferID != "attempt-2" || got.TransferErrorCode != "" {
			t.Fatalf("row = state %q transfer %q code %q, want the new attempt untouched", got.State, got.TransferID, got.TransferErrorCode)
		}
	})
	t.Run("an operator's cancel is the ending", func(t *testing.T) {
		c := startModelCopy(t, "tail_operator_cancel", nil)
		if err := c.h.store.SetModelSyncDownloadRequiredCode(store.FileRef{ModelID: c.file.ModelID, StorageID: c.file.StorageID, NodeID: c.file.NodeID}, copyTransfer, "canceled", messages.ErrorPeerTransferCanceled); err != nil {
			t.Fatal(err)
		}
		c.controllerCancels()
		c.sourceAnswers(refused(proto.ErrorPeerSourceReadFailed, sourceReadText))
		c.tailEnded()
		c.wantRow(proto.MFDownloadRequired, messages.ErrorPeerTransferCanceled, "canceled")
	})
	t.Run("the source does not answer in time", func(t *testing.T) {
		previous := modelSourceAccountTail
		modelSourceAccountTail = 50 * time.Millisecond
		t.Cleanup(func() { modelSourceAccountTail = previous })
		c := startModelCopy(t, "tail_no_answer", nil)
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		c.tailEnded()
		c.sourceAnswers(refused(proto.ErrorPeerSourceReadFailed, sourceReadText))
		c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
	})
	t.Run("the hub stops", func(t *testing.T) {
		previous := modelSourceAccountTail
		modelSourceAccountTail = time.Hour
		t.Cleanup(func() { modelSourceAccountTail = previous })
		c := startModelCopy(t, "tail_hub_stops", nil)
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		stopped := make(chan struct{})
		go func() { c.h.sessionWork.stop(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(3 * time.Second):
			t.Fatal("the wait for the source's answer held the hub's stop")
		}
		c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
	})
}

// While the copy still runs, the hub's relay path is unchanged: a source
// that could not dial falls back to the relay, and a busy relay parks the
// row as waiting.
//
// go test ./internal/server/hub -run '^TestARunningModelCopyStillFallsBackToTheRelay$' -count=1
func TestARunningModelCopyStillFallsBackToTheRelay(t *testing.T) {
	c := startModelCopy(t, "running_relay_busy", func(c *modelCopyUnderTest) archiveRelay {
		return func(context.Context, string, string, any) (json.RawMessage, error) {
			c.relays.Add(1)
			return nil, messages.PeerRelayBusy()
		}
	})
	c.sourceAnswers(rpcResponse{Result: json.RawMessage(`{"direct_dial_error":"dial tcp 192.0.2.2:12001: i/o timeout"}`)})
	err := <-c.result
	if !errors.Is(err, messages.ErrPeerRelayBusy) || c.relays.Load() != 1 {
		t.Fatalf("copy returned %v after %d relay call(s), want one busy relay", err, c.relays.Load())
	}
	if got := c.row(); got.State != proto.MFSyncing || got.TransferErrorCode != messages.ErrorPeerRelayBusy {
		t.Fatalf("row = state %q code %q, want syncing PEER_RELAY_BUSY", got.State, got.TransferErrorCode)
	}
}
