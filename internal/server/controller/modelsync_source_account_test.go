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

// targetReportedFirstAutomatic makes the copy targetReportedFirst starts one
// whose source the controller chose itself.
var targetReportedFirstAutomatic bool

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
	run := &modelSyncRun{transferID: transfer, cancel: cancel, automatic: targetReportedFirstAutomatic}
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

// A run its target's report released no longer drives the row, so an answer
// that would park a registered run as waiting (the relay is busy, a side's
// storage is being remounted) parks nothing: the row stays the target's
// report, and is not turned back to syncing with no run behind it.
//
// go test ./internal/server/controller -run '^TestAReleasedModelCopyParksNothing$' -count=1
func TestAReleasedModelCopyParksNothing(t *testing.T) {
	previous := modelSyncSourceAccountWait
	modelSyncSourceAccountWait = time.Minute
	t.Cleanup(func() { modelSyncSourceAccountWait = previous })
	remounting := func(target bool) error {
		agent := &proto.RPCError{Code: proto.ErrorStorageRemounting, Message: "the storage mounted on /mnt/share is being remounted; try again"}
		return fmt.Errorf("send peer model archive: %w", messages.PeerRemountRefused(target, messages.WrapProductError(agent.Code, agent.Message, nil, agent)))
	}
	for name, answer := range map[string]error{
		"the relay is busy":                   messages.PeerRelayBusy(),
		"the source's storage is remounting":  remounting(false),
		"the target's storage is remounting":  remounting(true),
		"the relay is busy, inside a wrapper": fmt.Errorf("relay peer connection: %w", messages.PeerRelayBusy()),
	} {
		t.Run(name, func(t *testing.T) {
			var remount *messages.PeerRemountRefusal
			if !errors.Is(answer, messages.ErrPeerRelayBusy) && !errors.As(answer, &remount) {
				t.Fatalf("fixture: %v is not an answer the copy parks for", answer)
			}
			_, row, c, _, answers, done := targetReportedFirst(t, proto.ErrorPeerReceiveInterrupted, "the archive stopped arriving")
			answers <- answer
			waitDone(t, done)
			got := row()
			if got.State != proto.MFFailed || got.TransferErrorCode != proto.ErrorPeerReceiveInterrupted || got.Message != "the archive stopped arriving" {
				t.Fatalf("row = state %q code %q message %q, want the target's report left as it was", got.State, got.TransferErrorCode, got.Message)
			}
			if c.syncs.current(store.ModelFileKey(got.ID)) != nil {
				t.Fatal("the released run registered itself again")
			}
		})
	}
}

// A registered run still parks: the target's failure report of a copy the
// relay turned away is a consequence of the wait, and the row goes back to
// syncing under the run that drives it.
//
// go test ./internal/server/controller -run '^TestARegisteredModelCopyStillParksOverItsTargetsReport$' -count=1
func TestARegisteredModelCopyStillParksOverItsTargetsReport(t *testing.T) {
	st, model, src, dst, _ := setupModelSyncController(t)
	const transfer = "still-registered"
	if err := st.BeginModelSync(store.FileRef{ModelID: model.ID, NodeID: dst.ID}, src.ID, transfer, 12); err != nil {
		t.Fatal(err)
	}
	mf, err := st.ModelFileByModelNode(model.ID, dst.ID)
	if err != nil {
		t.Fatal(err)
	}
	key := store.ModelFileKey(mf.ID)
	if err := st.UpdateModelFileStatus(dst.ID, proto.ModelFileStatus{Key: key, State: proto.MFFailed, TransferID: transfer, Acquisition: proto.ModelAcquirePeer, Message: "the archive stopped arriving", TransferErrorCode: proto.ErrorPeerReceiveInterrupted}); err != nil {
		t.Fatal(err)
	}
	c := New(st, &modelSyncHub{}, nil)
	run := &modelSyncRun{transferID: transfer, cancel: func() {}}
	c.syncs.register(key, run)
	changed, err := c.markModelSyncWaiting(key, run, mf, messages.PeerRelayBusy().Error(), messages.ErrorPeerRelayBusy)
	if err != nil || !changed {
		t.Fatalf("mark = %v %v, want the registered run's row parked", changed, err)
	}
	got, err := st.ModelFileByModelNode(model.ID, dst.ID)
	if err != nil || got.State != proto.MFSyncing || got.TransferErrorCode != messages.ErrorPeerRelayBusy {
		t.Fatalf("row = %+v err=%v, want syncing PEER_RELAY_BUSY", got, err)
	}
	// The event of the report it parked over finds the row syncing and
	// leaves the run in place.
	c.releaseTerminalModelSync(key)
	if c.syncs.current(key) != run {
		t.Fatal("the run that drives the parked row was released")
	}
	other := &modelSyncRun{transferID: transfer, cancel: func() {}}
	if changed, err := c.markModelSyncWaiting(key, other, mf, "x", messages.ErrorPeerRelayBusy); err != nil || changed {
		t.Fatalf("mark by a run that is not registered = %v %v, want nothing parked", changed, err)
	}
}

// A released run's term is over once any term ended after its release, also
// when the next term has begun in the same process; an automatically sourced
// copy that was released records the source's account like any other and
// starts no download from there.
//
// go test ./internal/server/controller -run '^TestAReleasedModelCopyAcrossTermsAndAutomaticSources$' -count=1
func TestAReleasedModelCopyAcrossTermsAndAutomaticSources(t *testing.T) {
	previous := modelSyncSourceAccountWait
	modelSyncSourceAccountWait = time.Minute
	t.Cleanup(func() { modelSyncSourceAccountWait = previous; targetReportedFirstAutomatic = false })
	const sourceText = "open model-2.safetensors: input/output error"
	t.Run("the term ended and the next one began", func(t *testing.T) {
		_, row, c, _, answer, done := targetReportedFirst(t, proto.ErrorPeerReceiveInterrupted, "the archive stopped arriving")
		c.syncs.cancelAll()
		c.syncs.reset()
		answer <- sourceRefusal(proto.ErrorPeerSourceReadFailed, sourceText)
		waitDone(t, done)
		if got := row(); got.State != proto.MFFailed || got.TransferErrorCode != proto.ErrorPeerReceiveInterrupted {
			t.Fatalf("row = state %q code %q, want the target's report: an ended term writes nothing", got.State, got.TransferErrorCode)
		}
	})
	t.Run("an automatically sourced copy", func(t *testing.T) {
		targetReportedFirstAutomatic = true
		t.Cleanup(func() { targetReportedFirstAutomatic = false })
		_, row, _, _, answer, done := targetReportedFirst(t, proto.ErrorPeerReceiveInterrupted, "the archive stopped arriving")
		answer <- sourceRefusal(proto.ErrorPeerSourceReadFailed, sourceText)
		waitDone(t, done)
		got := row()
		if got.State != proto.MFDownloadRequired || got.TransferErrorCode != proto.ErrorPeerSourceReadFailed || got.Acquisition != proto.ModelAcquirePeer {
			t.Fatalf("row = state %q code %q acquisition %q, want download_required with the source's code and no download started", got.State, got.TransferErrorCode, got.Acquisition)
		}
	})
}
