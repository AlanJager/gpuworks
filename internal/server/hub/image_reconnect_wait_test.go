package hub

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// An image request names a node whose agent has just lost its session and is
// reconnecting, as it does when the control-plane member it dialled through
// stops (GWKS-631). The request waits for the agent's next session, within the
// same budget a tunnel waits, instead of answering "target node is offline"
// for a node that is about to be back.

// pullingSession is an agent session for uuid that answers every image pull
// with "pulling" and reports each pull it was sent.
func pullingSession(h *Hub, uuid string, pulls chan<- proto.ImagePullParams) *Session {
	s := newSession(h, nil, nil)
	s.NodeUUID = uuid
	s.sendFn = func(_ string, id uint64, value any) error {
		request, ok := value.(rpcRequest)
		if !ok {
			return nil
		}
		if request.Method == proto.RPCImagePull {
			pulls <- request.Params.(proto.ImagePullParams)
		}
		body, _ := json.Marshal(rpcResponse{Result: json.RawMessage(`{"state":"pulling"}`)})
		s.dispatchRPCResp(proto.Envelope{T: proto.TRPCResp, ID: id, D: body})
		return nil
	}
	return s
}

// dropSession removes uuid's session as a disconnect would, leaving the
// node's row with its recent heartbeat.
func dropSession(h *Hub, uuid string) {
	h.mu.Lock()
	delete(h.sessions, uuid)
	h.waits.notify(uuid)
	h.recent.forget(uuid)
	h.mu.Unlock()
}

func TestPullImageWaitsForAReconnectingTarget(t *testing.T) {
	h, image, _, target := imageStallFixture(t, "pull_waits_for_reconnect")
	parked := parkSignal(t, h)

	type result struct {
		row *store.ImageNode
		err error
	}
	done := make(chan result, 1)
	go func() {
		row, err := h.PullImage(context.Background(), image.ID, target.UUID, imagecatalog.FetchRequest{Source: imagecatalog.SourceDefault})
		done <- result{row, err}
	}()
	parked(waitSiteSession)

	pulls := make(chan proto.ImagePullParams, 4)
	h.register(pullingSession(h, target.UUID, pulls))
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("PullImage while the target's agent reconnects: %v", r.err)
		}
		if r.row.State != store.ImageStatePulling || r.row.TransferID == "" {
			t.Fatalf("row = %+v, want a pulling transfer", r.row)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("PullImage never went on once the target's agent reconnected")
	}
	select {
	case params := <-pulls:
		if params.CanonicalRef != image.ImageRef {
			t.Fatalf("pull params = %+v, want the image %q", params, image.ImageRef)
		}
	case <-time.After(time.Second):
		t.Fatal("the pull was not sent on the agent's new session")
	}
}

func TestPullImageGivesUpOnAReconnectingTargetAfterTheBudget(t *testing.T) {
	h, image, _, target := imageStallFixture(t, "pull_reconnect_budget")
	h.waits.tunnelBudget = 100 * time.Millisecond

	start := time.Now()
	_, err := h.PullImage(context.Background(), image.ID, target.UUID, imagecatalog.FetchRequest{Source: imagecatalog.SourceDefault})
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "target node is offline") {
		t.Fatalf("err = %v, want the unchanged target-offline answer", err)
	}
	if elapsed < 100*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("gave up after %v, want the 100ms budget", elapsed)
	}
	if rows, _ := h.store.ImageNodesForImage(image.ID); len(rows) != 0 {
		t.Fatalf("rows = %+v, want none for a pull that never started", rows)
	}
}

func TestPullImageAnswersAGoneTargetAtOnce(t *testing.T) {
	h, image, _, target := imageStallFixture(t, "pull_gone_target")
	if err := h.store.TouchNodesAt(map[string]time.Time{target.UUID: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	_, err := h.PullImage(context.Background(), image.ID, target.UUID, imagecatalog.FetchRequest{Source: imagecatalog.SourceDefault})
	if err == nil || !strings.Contains(err.Error(), "target node is offline") {
		t.Fatalf("err = %v, want the target-offline answer", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("a node gone for a minute took %v to be refused, want at once", elapsed)
	}
}

// The agents behind one stopped member drop together, so a copy's source can
// be reconnecting as well as its target. The copy waits for both within one
// budget and is then sent on the source's new session.
func TestPeerImageSyncWaitsForAReconnectingTargetAndSource(t *testing.T) {
	h, image, source, target, sent := relayWiringFixture(t, "peer_sync_waits_for_reconnect")
	h.mu.RLock()
	sourceSession, targetSession := h.sessions[source.UUID], h.sessions[target.UUID]
	h.mu.RUnlock()
	dropSession(h, source.UUID)
	dropSession(h, target.UUID)
	parked := parkSignal(t, h)

	done := make(chan error, 1)
	go func() {
		_, err := h.SyncImageFromRate(context.Background(), image.ID, target.UUID, source.UUID, 0)
		done <- err
	}()
	parked(waitSiteSession)
	h.register(targetSession)
	parked(waitSiteSession)
	h.register(sourceSession)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("peer sync while both agents reconnect: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("peer sync never went on once both agents reconnected")
	}
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Fatal("the copy did not reach the source's new session")
	}
}

func TestPeerImageSyncGivesUpOnAReconnectingTargetAfterTheBudget(t *testing.T) {
	h, image, source, target, _ := relayWiringFixture(t, "peer_sync_reconnect_budget")
	h.waits.tunnelBudget = 100 * time.Millisecond
	dropSession(h, target.UUID)

	start := time.Now()
	_, err := h.SyncImageFromRate(context.Background(), image.ID, target.UUID, source.UUID, 0)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "target node is offline") {
		t.Fatalf("err = %v, want the unchanged target-offline answer", err)
	}
	if elapsed < 100*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("gave up after %v, want the 100ms budget", elapsed)
	}
}
