package hub

import (
	"context"
	"errors"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const imageArchiveMaxBytes int64 = 500 << 30

// imageTransferConfirmWait bounds an archive that was sent but never loaded.
var imageTransferConfirmWait = 2 * time.Minute

// SyncImage starts a direct source-to-target image transfer. A source is
// mandatory; a relay preserves the selected source and target nodes.
func (h *Hub) SyncImage(ctx context.Context, imageID uint, targetNodeUUID string) (*store.ImageNode, error) {
	return nil, errors.New("source node is required for direct image sync")
}

// SyncImageFrom starts the same relay while honoring the source node selected
// for this deployment.
func (h *Hub) SyncImageFrom(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string) (*store.ImageNode, error) {
	return h.SyncImageFromRate(ctx, imageID, targetNodeUUID, sourceNodeUUID, 0)
}

func (h *Hub) SyncImageFromRate(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string, rateLimitKiB int64) (*store.ImageNode, error) {
	return h.syncImageDirect(ctx, imageID, targetNodeUUID, sourceNodeUUID, rateLimitKiB, false)
}

// SyncImageDirectFrom is SyncImageFromRate without the relay: the source
// connects to the target or the copy fails. A launch copies this way, because
// its replica pulls the image when the copy fails, and a relay through the
// management server would keep it waiting on the slowest path there is.
func (h *Hub) SyncImageDirectFrom(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string, rateLimitKiB int64) (*store.ImageNode, error) {
	return h.startImageSync(ctx, imageID, targetNodeUUID, sourceNodeUUID, rateLimitKiB, false, false)
}

func (h *Hub) syncImageDirect(ctx context.Context, imageID uint, targetNodeUUID, requestedSourceNodeUUID string, rateLimitKiB int64, force bool) (*store.ImageNode, error) {
	return h.startImageSync(ctx, imageID, targetNodeUUID, requestedSourceNodeUUID, rateLimitKiB, force, true)
}

func (h *Hub) startImageSync(ctx context.Context, imageID uint, targetNodeUUID, requestedSourceNodeUUID string, rateLimitKiB int64, force, relay bool) (*store.ImageNode, error) {
	epoch, done, ok := h.sessionWork.begin()
	if !ok {
		return nil, errSessionsStopped
	}
	defer done()
	requestedSourceNodeUUID = strings.TrimSpace(requestedSourceNodeUUID)
	if requestedSourceNodeUUID == "" {
		return nil, errors.New("source node is required for direct image sync")
	}
	if rateLimitKiB < 0 {
		return nil, errors.New("image sync rate limit must be non-negative")
	}
	image, err := h.store.GetImage(imageID)
	if err != nil {
		return nil, err
	}
	target, err := h.store.NodeByUUID(targetNodeUUID)
	if err != nil {
		return nil, err
	}
	// One wait budget for both nodes: the agents behind a stopped member
	// reconnect together, so the source may be reconnecting too.
	waitCtx, cancelWait := context.WithTimeout(ctx, h.tunnelWaitBudget())
	defer cancelWait()
	if !h.awaitReconnect(ctx, waitCtx, target.UUID) {
		return nil, errors.New("target node is offline")
	}
	if existing, err := h.store.ImageNode(image.ID, target.ID); err == nil {
		if existing.State == store.ImageStatePresent && !force {
			return existing, nil
		}
		if existing.State == store.ImageStateSyncing && !force && !(existing.TransferErrorCode == messages.ErrorPeerRelayBusy && !h.ownsImageSync(existing.TransferID)) {
			h.watchDirectImageTransfer(image.ID, target.ID)
			sourceNode, sourceErr := h.store.NodeByID(existing.SourceNodeID)
			if sourceErr != nil || sourceNode.UUID != requestedSourceNodeUUID {
				return nil, errors.New("target is already syncing this image from a different source node")
			}
			return existing, nil
		}
		if existing.State == store.ImageStateSyncing && force && (h.ownsImageSync(existing.TransferID) || (existing.TransferErrorCode != messages.ErrorPeerRelayBusy && time.Since(existing.UpdatedAt) < 2*time.Minute)) {
			// A reconnect can race an archive that is still alive. Keep the
			// existing transfer and let its original completion update the row.
			h.watchDirectImageTransfer(image.ID, target.ID)
			return existing, nil
		}
	}
	// Whether the source made it back is read below, with its row.
	h.awaitReconnect(ctx, waitCtx, requestedSourceNodeUUID)
	var source *store.ImageNode
	rows, err := h.store.ImageNodesForImage(image.ID)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].NodeID == target.ID || rows[i].State != store.ImageStatePresent {
			continue
		}
		node, nodeErr := h.store.NodeByID(rows[i].NodeID)
		if nodeErr == nil && h.Online(node.UUID) && node.UUID == requestedSourceNodeUUID {
			source = &rows[i]
			break
		}
	}
	if source == nil {
		return nil, errors.New("selected source node is offline or no longer has this image")
	}
	sourceNode, err := h.store.NodeByID(source.NodeID)
	if err != nil {
		return nil, err
	}
	if sourceNode.ID == target.ID {
		return nil, errors.New("source and target nodes must be different")
	}
	if !h.Online(sourceNode.UUID) {
		return nil, errors.New("selected source node is offline")
	}
	transferID := auth.NewUUID()
	sizeBytes := source.SizeBytes
	var targetRow *store.ImageNode
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		current, err := h.store.ImageNode(image.ID, target.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if errors.Is(err, store.ErrNotFound) {
			current = nil
		}
		if current != nil && h.reuseImageSync(current, force) {
			return current, nil
		}
		var started bool
		targetRow, started, err = h.store.TryStartImageTransfer(ctx, current, &store.ImageNode{
			ImageID: image.ID, NodeID: target.ID, State: store.ImageStateSyncing, SizeBytes: sizeBytes,
			TransferID: transferID, SourceNodeID: source.NodeID, Source: "peer", RateLimitKiB: rateLimitKiB,
			Message: "starting direct peer sync",
		})
		if err != nil {
			return nil, err
		}
		if started {
			break
		}
	}
	copyCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopEpoch := context.AfterFunc(epoch, cancel)
	h.imageSyncMu.Lock()
	if h.imageSyncOwners == nil {
		h.imageSyncOwners = make(map[string]context.CancelFunc)
	}
	h.imageSyncOwners[transferID] = cancel
	h.imageSyncMu.Unlock()
	// A cancellation can win after the database claim but before this local
	// cancel function was registered. Do not launch that already-stopped work.
	current, err := h.store.ImageNode(image.ID, target.ID)
	if err != nil || current.TransferID != transferID || current.State != store.ImageStateSyncing {
		h.imageSyncMu.Lock()
		delete(h.imageSyncOwners, transferID)
		h.imageSyncMu.Unlock()
		stopEpoch()
		cancel()
		return current, err
	}
	h.watchDirectImageTransfer(image.ID, target.ID)
	confirmationWait := imageTransferConfirmWait
	h.trackSessionWork(func() {
		defer stopEpoch()
		h.runDirectImageSync(copyCtx, image, target, sourceNode, target.ID, transferID, sizeBytes, rateLimitKiB, confirmationWait, relay)
	})
	return targetRow, nil
}

// reuseImageSync preserves peer recovery while respecting another acquisition
// source's live attempt. Force is never permission to steal a fresh local load
// or registry pull observed after source validation.
func (h *Hub) reuseImageSync(row *store.ImageNode, force bool) bool {
	if row.Source != "peer" {
		return imageRowActive(row) && !(force && row.State == store.ImageStatePresent)
	}
	if row.State == store.ImageStatePresent {
		return !force
	}
	if row.State != store.ImageStateSyncing && row.State != store.ImageStatePulling {
		return false
	}
	owned := h.ownsImageSync(row.TransferID)
	if row.TransferErrorCode == messages.ErrorPeerRelayBusy && !owned {
		return false
	}
	return !force || owned || time.Since(row.UpdatedAt) < 2*time.Minute
}

// RetryImageSync resets a failed transfer and starts it again. Docker save is
// not seekable, so retries always restart from byte zero.
func (h *Hub) RetryImageSync(ctx context.Context, imageID uint, targetNodeUUID string) (*store.ImageNode, error) {
	_, done, ok := h.sessionWork.begin()
	if !ok {
		return nil, errSessionsStopped
	}
	defer done()
	image, err := h.store.GetImage(imageID)
	if err != nil {
		return nil, err
	}
	target, err := h.store.NodeByUUID(targetNodeUUID)
	if err != nil {
		return nil, err
	}
	row, err := h.store.ImageNode(image.ID, target.ID)
	if err != nil {
		return nil, err
	}
	if row.SourceNodeID == 0 {
		return nil, errors.New("failed image sync has no source node to retry")
	}
	source, err := h.store.NodeByID(row.SourceNodeID)
	if err != nil {
		return nil, err
	}
	return h.syncImageDirect(ctx, imageID, targetNodeUUID, source.UUID, row.LastRateLimitKiB, true)
}

// imageCopyRequest is one attempt of a copy between two nodes. It may fall
// back to the relay only when the copy was started as one that may (relay)
// and both nodes let the management network carry storage sync.
func imageCopyRequest(image *store.Image, source, target *store.Node, path netplan.StoragePath, transferID string, sizeBytes, rateLimitKiB int64, relay bool) proto.ImageSyncCopyRequest {
	return proto.ImageSyncCopyRequest{
		TransferID: transferID, ImageRef: image.ImageRef, SourceNodeUUID: source.UUID, TargetNodeUUID: target.UUID,
		SourceIP: path.SourceIP, TargetIP: path.TargetIP, ExpectedBytes: sizeBytes, RateLimitKBs: int(rateLimitKiB),
		AllowRelay: relay && network.PeerRelayAllowed(source, target),
	}
}

func (h *Hub) runDirectImageSync(ctx context.Context, image *store.Image, target, source *store.Node, nodeID uint, transferID string, sizeBytes, rateLimitKiB int64, confirmationWait time.Duration, relay bool) {
	defer func() {
		h.imageSyncMu.Lock()
		cancel := h.imageSyncOwners[transferID]
		delete(h.imageSyncOwners, transferID)
		h.imageSyncMu.Unlock()
		if cancel != nil {
			cancel()
		}
	}()
	var result proto.ImageSyncCopyResult
	for {
		path, err := h.storagePath(source, target)
		if err != nil {
			_ = h.store.FailImageSyncIfActive(image.ID, nodeID, transferID, err.Error())
			return
		}
		result, err = h.copyImagePath(ctx, imageCopyRequest(image, source, target, path, transferID, sizeBytes, rateLimitKiB, relay), func() {
			_, _ = h.store.MarkImageSyncWaiting(image.ID, nodeID, transferID, messages.PeerRelayBusy().Error(), messages.ErrorPeerRelayBusy)
		})
		if !errors.Is(err, messages.ErrPeerRelayBusy) {
			if err != nil {
				code := ""
				if errors.Is(err, errDirectPeerConnection) {
					code = messages.ErrorPeerDirectConnectFailed
				}
				h.failOwnedImageSync(image.ID, nodeID, transferID, err.Error(), code)
				return
			}
			break
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		freshSource, e := h.store.NodeByID(source.ID)
		if e != nil {
			_ = h.store.FailImageSyncIfActive(image.ID, nodeID, transferID, "selected source is unavailable")
			return
		}
		freshTarget, e := h.store.NodeByID(target.ID)
		sourceRow, rowErr := h.store.ImageNode(image.ID, source.ID)
		if e != nil || rowErr != nil || sourceRow.State != store.ImageStatePresent || !h.Online(freshSource.UUID) || !h.Online(freshTarget.UUID) {
			_ = h.store.FailImageSyncIfActive(image.ID, nodeID, transferID, "selected peer is no longer available")
			return
		}
		source, target = freshSource, freshTarget
		nextID := auth.NewUUID()
		h.imageSyncMu.Lock()
		cancel := h.imageSyncOwners[transferID]
		if cancel == nil || ctx.Err() != nil {
			h.imageSyncMu.Unlock()
			return
		}
		changed, e := h.store.RestartImageSyncIfActive(image.ID, nodeID, transferID, nextID, source.ID, sizeBytes, rateLimitKiB)
		if changed {
			delete(h.imageSyncOwners, transferID)
			h.imageSyncOwners[nextID] = cancel
			transferID = nextID
		}
		h.imageSyncMu.Unlock()
		if e != nil || !changed {
			return
		}
		h.watchDirectImageTransfer(image.ID, nodeID)
	}
	h.finishDirectImageSync(ctx, image.ID, nodeID, transferID, result, confirmationWait)
}

// failOwnedImageSync records the copy's own failure, unless the transfer has
// been taken from this goroutine: an operator's cancel takes the owner under
// imageSyncMu and then writes its own reason, and the copy it cancelled
// returns "context canceled" in between. Checking the owner under the same
// lock keeps that error from replacing the reason. A stop of the hub's
// sessions cancels without taking the owner, so the copy still records it.
func (h *Hub) failOwnedImageSync(imageID, nodeID uint, transferID, message, code string) {
	h.imageSyncMu.Lock()
	defer h.imageSyncMu.Unlock()
	if h.imageSyncOwners[transferID] == nil {
		return
	}
	_ = h.store.FailImageSyncIfActiveCode(imageID, nodeID, transferID, message, code)
}

// finishDirectImageSync records what a peer copy that returned without an
// error did, and waits for the target to confirm its load.
func (h *Hub) finishDirectImageSync(ctx context.Context, imageID, nodeID uint, transferID string, result proto.ImageSyncCopyResult, confirmationWait time.Duration) {
	if result.InProgress {
		// The target agent already runs another receiver for this image, so
		// nothing will ever report on the transfer id we just wrote. Leaving
		// the row syncing would strand it with no timer to fail it.
		if result.TransferID != transferID {
			_ = h.store.FailImageSyncIfActive(imageID, nodeID, transferID, "target node already has an active transfer for this image; retry after it finishes")
		}
		return
	}
	h.log.Info("peer image archive transferred", "transfer_id", transferID, "transport", result.Transport)
	if result.Bytes > imageArchiveMaxBytes {
		_ = h.store.FailImageSyncIfActive(imageID, nodeID, transferID, "image archive exceeded 500 GiB transfer limit")
		return
	}
	// The target's own count is a sample taken about once a second; the
	// sender's is the whole archive.
	_, _ = h.store.RecordImageTransferBytes(imageID, nodeID, transferID, result.Bytes)
	h.awaitImageConfirmation(ctx, imageID, nodeID, transferID, "image archive transferred, but target did not confirm completion", confirmationWait)
}

// trackImageTransfer runs one server-relayed transfer in the background and
// owns the whole ledger state machine around it: throttled progress while the
// stream is live, a failure recorded with whatever the copy reported, and the
// guard that refuses to leave a row syncing forever when the target never
// confirms its load. Every relay — peer save/load, offline blob, archive URL —
// goes through here, so the three cannot drift apart.
func (h *Hub) trackImageTransfer(ctx context.Context, imageID, nodeID uint, transferID string, sizeBytes int64, copy func(context.Context, func(int64)) (int64, error)) {
	epoch, done, ok := h.sessionWork.begin()
	if !ok {
		return
	}
	defer done()
	if ctx == nil {
		ctx = context.Background()
	}
	copyCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopEpoch := context.AfterFunc(epoch, cancel)
	confirmationWait := imageTransferConfirmWait
	h.trackSessionWork(func() {
		defer cancel()
		defer stopEpoch()
		started := time.Now()
		var progressLimiter imageSyncProgressLimiter
		persistProgress := func(done int64, force bool) {
			elapsed := time.Since(started)
			if !progressLimiter.allow(elapsed, force) {
				return
			}
			seconds := elapsed.Seconds()
			var rate int64
			if seconds > 0 && !force {
				rate = int64(float64(done) / seconds)
			}
			_, _ = h.store.UpdateImageSyncProgressIfActive(imageID, nodeID, transferID, sizeBytes, done, rate)
		}
		bytes, copyErr := copy(copyCtx, func(done int64) {
			// The counter that reaches the declared size is the final
			// observation, and it must be written now: the copy callback runs
			// before the last chunk is handed to the target, so the target's
			// own present report cannot land first and deactivate the row.
			// Throttled, the last sample the row keeps is whatever the first
			// second happened to see, and a present image would be recorded as
			// a few KiB transferred.
			persistProgress(done, sizeBytes > 0 && done >= sizeBytes)
		})
		if copyErr != nil {
			persistProgress(bytes, true)
			_ = h.store.FailImageSyncIfActive(imageID, nodeID, transferID, copyErr.Error())
			return
		}
		// The target agent reports present/failed only after its load returns.
		// Keep the ledger syncing here so io.Copy completion is not mistaken for
		// a successful image import. The final count is written whether or not
		// that report has already finished the row.
		_, _ = h.store.RecordImageTransferBytes(imageID, nodeID, transferID, bytes)
		h.awaitImageConfirmation(copyCtx, imageID, nodeID, transferID, "image archive transferred, but target docker load did not confirm completion", confirmationWait)
	})
}

// awaitImageConfirmation stays inside the counted copy workflow. A detached
// timer could otherwise write to a closed store minutes after Hub shutdown.
func (h *Hub) awaitImageConfirmation(ctx context.Context, imageID, nodeID uint, transferID, message string, wait time.Duration) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
		_ = h.store.FailImageSyncIfActive(imageID, nodeID, transferID, message)
	}
}
