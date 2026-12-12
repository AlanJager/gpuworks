package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// sourceRefusal is the error the hub returns for a send the source's agent
// refused with code: the agent's coded refusal inside a product error.
func sourceRefusal(code, text string) error {
	agent := &proto.RPCError{Code: code, Message: text, Params: map[string]any{"reason": text}}
	return fmt.Errorf("send peer model archive: %w", messages.WrapProductError(code, text, agent.Params, agent))
}

// targetReportedFirst starts a model copy whose send is still out, applies
// the target's failure report (code, text) and routes its event, the way the
// controller sees a target whose report is handled before the source's
// answer. answer then gives the hub's result for the send; done is closed
// when the copy's goroutine returned.
func targetReportedFirst(t *testing.T, code, text string) (st *store.Store, row func() *store.ModelFile, c *Controller, copyCtx func() context.Context, answer chan error, done chan struct{}) {
	t.Helper()
	st, model, src, dst, _ := setupModelSyncController(t)
	const transfer = "target-first"
	if err := st.BeginModelSync(store.FileRef{ModelID: model.ID, NodeID: dst.ID}, src.ID, transfer, 12); err != nil {
		t.Fatal(err)
	}
	mf, err := st.ModelFileByModelNode(model.ID, dst.ID)
	if err != nil {
		t.Fatal(err)
	}
	answer = make(chan error, 1)
	sending := make(chan context.Context, 1)
	hub := &modelSyncHub{copyFn: func(ctx context.Context, req proto.ModelSyncCopyRequest) (proto.ModelSyncCopyResult, error) {
		sending <- ctx
		// The hub's send returns when the source answers or the copy is
		// cancelled, whichever comes first.
		select {
		case <-ctx.Done():
			return proto.ModelSyncCopyResult{TransferID: req.TransferID}, ctx.Err()
		case err := <-answer:
			return proto.ModelSyncCopyResult{TransferID: req.TransferID}, err
		}
	}}
	c = New(st, hub, nil)
	key := store.ModelFileKey(mf.ID)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	run := &modelSyncRun{transferID: transfer, cancel: cancel}
	c.syncs.register(key, run)
	done = make(chan struct{})
	go func() {
		defer close(done)
		c.runModelSync(ctx, key, run, peerSource{node: src, path: "/models/Qwen3", sizeBytes: 12}, dst, mf, netplan.StoragePath{})
	}()
	var sendCtx context.Context
	select {
	case sendCtx = <-sending:
	case <-time.After(3 * time.Second):
		t.Fatal("the send did not start")
	}
	if err := st.UpdateModelFileStatus(dst.ID, proto.ModelFileStatus{Key: key, State: proto.MFFailed, TransferID: transfer, Acquisition: proto.ModelAcquirePeer, Message: text, TransferErrorCode: code}); err != nil {
		t.Fatal(err)
	}
	c.releaseTerminalModelSync(key)
	if c.syncs.current(key) != nil {
		t.Fatal("the target's report did not release the run: a retry would be held up")
	}
	row = func() *store.ModelFile {
		t.Helper()
		got, err := st.ModelFileByModelNode(model.ID, dst.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	return st, row, c, func() context.Context { return sendCtx }, answer, done
}

func waitDone(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the copy did not return")
	}
}

// A model copy whose source could not read its own copy ends with the
// source's code and reason although the target's report (the archive stopped
// arriving) was handled first: the run is released but not cancelled at
// once, so the source's answer still arrives (ADR 0127 decision 5,
// GWKS-1060).
//
// go test ./internal/server/controller -run '^TestAModelCopyKeepsTheSourcesAccountWhenTheTargetReportedFirst$' -count=1
func TestAModelCopyKeepsTheSourcesAccountWhenTheTargetReportedFirst(t *testing.T) {
	const sourceText = "stream model archive: open /models/Qwen3/model-2.safetensors: no such file or directory"
	for _, reported := range []string{proto.ErrorPeerReceiveInterrupted, proto.ErrorPeerTransferFailed} {
		for _, code := range []string{proto.ErrorPeerSourceReadFailed, proto.ErrorPeerSourceUnavailable} {
			t.Run(reported+" then "+code, func(t *testing.T) {
				_, row, _, copyCtx, answer, done := targetReportedFirst(t, reported, "the archive stopped arriving")
				if err := copyCtx().Err(); err != nil {
					t.Fatalf("the send was cancelled before the source could answer: %v", err)
				}
				answer <- sourceRefusal(code, sourceText)
				waitDone(t, done)
				got := row()
				if got.State != proto.MFDownloadRequired || got.TransferErrorCode != code || got.Message != "send peer model archive: "+sourceText {
					t.Fatalf("row = state %q code %q message %q, want download_required with the source's code and reason", got.State, got.TransferErrorCode, got.Message)
				}
			})
		}
	}
}

// What a run released by its target's report may still record is the
// source's account of its own copy and nothing else: another answer, no
// answer within the wait, a cause the target knows, and a term that ended
// all leave the row as the target's report left it.
//
// go test ./internal/server/controller -run '^TestAReleasedModelCopyRecordsOnlyTheSourcesAccount$' -count=1
func TestAReleasedModelCopyRecordsOnlyTheSourcesAccount(t *testing.T) {
	previous := modelSyncSourceAccountWait
	t.Cleanup(func() { modelSyncSourceAccountWait = previous })
	asReported := func(t *testing.T, got *store.ModelFile, code, text string) {
		t.Helper()
		if got.State != proto.MFFailed || got.TransferErrorCode != code || got.Message != text {
			t.Fatalf("row = state %q code %q message %q, want the target's report: failed %s %q", got.State, got.TransferErrorCode, got.Message, code, text)
		}
	}
	t.Run("the source answers with its fallback", func(t *testing.T) {
		modelSyncSourceAccountWait = time.Minute
		_, row, _, _, answer, done := targetReportedFirst(t, proto.ErrorPeerReceiveInterrupted, "the archive stopped arriving")
		answer <- sourceRefusal(proto.ErrorPeerTransferFailed, "write tcp: broken pipe")
		waitDone(t, done)
		asReported(t, row(), proto.ErrorPeerReceiveInterrupted, "the archive stopped arriving")
	})
	t.Run("the server's own ending", func(t *testing.T) {
		modelSyncSourceAccountWait = time.Minute
		_, row, _, _, answer, done := targetReportedFirst(t, proto.ErrorPeerReceiveInterrupted, "the archive stopped arriving")
		answer <- messages.PeerSourceUnavailable("selected source is no longer available")
		waitDone(t, done)
		asReported(t, row(), proto.ErrorPeerReceiveInterrupted, "the archive stopped arriving")
	})
	t.Run("the source does not answer within the wait", func(t *testing.T) {
		modelSyncSourceAccountWait = 50 * time.Millisecond
		_, row, _, copyCtx, _, done := targetReportedFirst(t, proto.ErrorPeerReceiveInterrupted, "the archive stopped arriving")
		waitDone(t, done)
		if !errors.Is(copyCtx().Err(), context.Canceled) {
			t.Fatalf("the send was not cancelled once the wait was over: %v", copyCtx().Err())
		}
		asReported(t, row(), proto.ErrorPeerReceiveInterrupted, "the archive stopped arriving")
	})
	t.Run("the target knows the cause", func(t *testing.T) {
		modelSyncSourceAccountWait = time.Minute
		_, row, _, copyCtx, _, done := targetReportedFirst(t, proto.ErrorPeerTargetDiskFull, "no space left on device")
		// Nothing to wait for: the send is cancelled at once, as before.
		waitDone(t, done)
		if !errors.Is(copyCtx().Err(), context.Canceled) {
			t.Fatalf("the send was not cancelled: %v", copyCtx().Err())
		}
		asReported(t, row(), proto.ErrorPeerTargetDiskFull, "no space left on device")
	})
	t.Run("the term ended while the source's answer was out", func(t *testing.T) {
		modelSyncSourceAccountWait = time.Minute
		_, row, c, _, answer, done := targetReportedFirst(t, proto.ErrorPeerReceiveInterrupted, "the archive stopped arriving")
		c.syncs.cancelAll()
		answer <- sourceRefusal(proto.ErrorPeerSourceReadFailed, "open model-2.safetensors: input/output error")
		waitDone(t, done)
		asReported(t, row(), proto.ErrorPeerReceiveInterrupted, "the archive stopped arriving")
	})
}
