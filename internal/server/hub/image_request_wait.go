package hub

import (
	"context"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Image actions an operator asks for through the API wait for a reconnecting
// agent; the same actions started by the controller or a background resume do
// not.
//
// An operator's pull or copy can name a node whose agent dropped a moment ago
// and is reconnecting, for example through another control-plane member after
// the one it dialled stopped. Answering "offline" then fails a request the
// reconnect makes possible seconds later, so the request first waits for the
// node's next session, within the budget a gateway tunnel waits
// (tunnelWaitBudget). A node that does not come back in time, or was not
// reconnecting at all, is answered by the plain method exactly as before.
//
// The controller calls the plain methods (PullImage, SyncImageFromRate,
// SyncImageDirectFrom, WatchImageTransfer). Its queues have one worker each,
// and a wait there would hold every other deployment behind one dropped
// agent; the next reconcile tries again instead.

// PullImageForRequest is PullImage for an operator's request: a target whose
// agent is reconnecting is waited for first.
func (h *Hub) PullImageForRequest(ctx context.Context, imageID uint, targetNodeUUID string, fetch imagecatalog.FetchRequest) (*store.ImageNode, error) {
	if err := h.awaitReconnecting(ctx, targetNodeUUID); err != nil {
		return nil, err
	}
	return h.PullImage(ctx, imageID, targetNodeUUID, fetch)
}

// SyncImageFromRateForRequest is SyncImageFromRate for an operator's request:
// the target and the source are waited for within one budget. The agents
// behind a stopped member drop together, so both may be reconnecting.
func (h *Hub) SyncImageFromRateForRequest(ctx context.Context, imageID uint, targetNodeUUID, sourceNodeUUID string, rateLimitKiB int64) (*store.ImageNode, error) {
	if err := h.awaitReconnecting(ctx, targetNodeUUID, sourceNodeUUID); err != nil {
		return nil, err
	}
	return h.SyncImageFromRate(ctx, imageID, targetNodeUUID, sourceNodeUUID, rateLimitKiB)
}

// RetryImageSyncForRequest is RetryImageSync for an operator's request: the
// target and the source the row records are waited for within one budget.
func (h *Hub) RetryImageSyncForRequest(ctx context.Context, imageID uint, targetNodeUUID string) (*store.ImageNode, error) {
	nodes := []string{targetNodeUUID}
	if source := h.recordedSyncSource(imageID, targetNodeUUID); source != "" {
		nodes = append(nodes, source)
	}
	if err := h.awaitReconnecting(ctx, nodes...); err != nil {
		return nil, err
	}
	return h.RetryImageSync(ctx, imageID, targetNodeUUID)
}

// recordedSyncSource is the UUID of the node a target's copy of an image came
// from, or "" when there is none to read; RetryImageSync reports why.
func (h *Hub) recordedSyncSource(imageID uint, targetNodeUUID string) string {
	target, err := h.store.NodeByUUID(targetNodeUUID)
	if err != nil {
		return ""
	}
	row, err := h.store.ImageNode(imageID, target.ID)
	if err != nil || row.SourceNodeID == 0 {
		return ""
	}
	source, err := h.store.NodeByID(row.SourceNodeID)
	if err != nil {
		return ""
	}
	return source.UUID
}

// awaitReconnecting waits, one budget for all, for each node with no session
// here whose agent was seen within nodeRecentlyOnlineWindow to register its
// next one. It returns nil when the request can go on: every node has a
// session, or one did not come back in time or was not reconnecting, which the
// action then answers as it always has. It fails only when the request itself
// ended: the caller's own cancel or deadline (ctx's error, never read as the
// node being offline), or StopSessions, which does not wait for it.
func (h *Hub) awaitReconnecting(ctx context.Context, uuids ...string) error {
	epoch, done, ok := h.sessionWork.begin()
	if !ok {
		return errSessionsStopped
	}
	defer done()
	waitCtx, cancel := context.WithTimeout(ctx, h.tunnelWaitBudget())
	defer cancel()
	stop := context.AfterFunc(epoch, cancel)
	defer stop()
	for _, uuid := range uuids {
		uuid = strings.TrimSpace(uuid)
		if uuid == "" {
			continue
		}
		if _, _, err := h.awaitSession(ctx, waitCtx, uuid, nil); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if epoch.Err() != nil {
				return errSessionsStopped
			}
			return nil
		}
	}
	return nil
}
