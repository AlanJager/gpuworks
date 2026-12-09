package hub

import (
	"context"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// What a direct peer image copy that returned records when it cannot finish:
// a target already receiving the image, an archive over the limit, and a
// target that never confirms its load each end with their own code
// (GWKS-1016).
//
// go test ./internal/server/hub -run '^TestADirectImageCopyThatCannotFinishRecordsWhy$' -count=1
func TestADirectImageCopyThatCannotFinishRecordsWhy(t *testing.T) {
	for _, c := range []struct {
		name   string
		result proto.ImageSyncCopyResult
		code   string
	}{
		{"target already receiving another transfer", proto.ImageSyncCopyResult{TransferID: "other", InProgress: true}, messages.ErrorPeerTargetBusy},
		{"archive over the limit", proto.ImageSyncCopyResult{TransferID: "copy", Bytes: imageArchiveMaxBytes + 1}, messages.ErrorPeerArchiveTooLarge},
		{"target never confirms its load", proto.ImageSyncCopyResult{TransferID: "copy", Bytes: 15}, messages.ErrorPeerTargetUnconfirmed},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, image, source, target := imageStallFixture(t, "ending_"+strings.NewReplacer(" ", "_").Replace(c.name))
			if _, err := h.store.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: target.ID, SourceNodeID: source.ID, Source: "peer", State: store.ImageStateSyncing, TransferID: "copy"}); err != nil {
				t.Fatal(err)
			}
			h.finishDirectImageSync(context.Background(), image.ID, target.ID, "copy", c.result, time.Millisecond)
			row, err := h.store.ImageNode(image.ID, target.ID)
			if err != nil {
				t.Fatal(err)
			}
			if row.State != store.ImageStateFailed || row.TransferErrorCode != c.code || row.Message == "" {
				t.Fatalf("row = state %s code %q message %q, want failed %s with its fallback", row.State, row.TransferErrorCode, row.Message, c.code)
			}
		})
	}
}

// A copy whose driver is gone is started again from its source. A source
// that is online but no longer holds the image is unavailable: it never
// sent, so this is not PEER_SOURCE_DISCONNECTED, and since it is online it
// is not PEER_TRANSFER_INTERRUPTED either (ADR 0127 decision 5).
//
// go test ./internal/server/hub -run '^TestTakingOverAnImageCopyFromASourceWithoutTheImageIsSourceUnavailable$' -count=1
func TestTakingOverAnImageCopyFromASourceWithoutTheImageIsSourceUnavailable(t *testing.T) {
	h, image, source, target, agents := orphanedImageCopy(t, "takeover_source_lost_image")
	if _, err := h.store.UpsertImageNode(&store.ImageNode{ImageID: image.ID, NodeID: source.ID, State: store.ImageStateAbsent}); err != nil {
		t.Fatal(err)
	}
	agents.connect(h, target, "target")
	agents.connect(h, source, "source")
	if _, err := h.SyncImageFromRate(context.Background(), image.ID, target.UUID, source.UUID, 0); err == nil {
		t.Fatal("a start from a source without the image succeeded")
	}
	row, err := h.store.ImageNode(image.ID, target.ID)
	if err != nil || row.State != store.ImageStateFailed || row.TransferErrorCode != messages.ErrorPeerSourceUnavailable || row.LastTransferID != "gone-driver" {
		t.Fatalf("row = %+v err=%v, want failed %s", row, err, messages.ErrorPeerSourceUnavailable)
	}
}

// A copy whose driver is gone, whose source stays online, but which cannot be
// started again within the grace ends with PEER_TAKEOVER_FAILED (a source
// that stayed away is PEER_TRANSFER_INTERRUPTED).
//
// go test ./internal/server/hub -run '^TestAnImageCopyThatCannotBeTakenOverWithinTheGraceRecordsWhy$' -count=1
func TestAnImageCopyThatCannotBeTakenOverWithinTheGraceRecordsWhy(t *testing.T) {
	h, image, source, target, agents := orphanedImageCopy(t, "takeover_retries_fail")
	agents.connect(h, target, "target")
	agents.connect(h, source, "source")
	row, err := h.store.ImageNode(image.ID, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Every start fails (here, because the watcher's context has ended), and
	// the row has been watched for longer than the grace.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	watch := &imageOrphanWatch{since: h.now().Add(-imageTakeoverGrace - time.Second)}
	if !watch.check(ctx, h, row) {
		t.Fatal("the watcher did not handle a row whose target is connected here")
	}
	row, err = h.store.ImageNode(image.ID, target.ID)
	if err != nil || row.State != store.ImageStateFailed || row.TransferErrorCode != messages.ErrorPeerTakeoverFailed || row.LastTransferID != "gone-driver" {
		t.Fatalf("row = %+v err=%v, want failed %s", row, err, messages.ErrorPeerTakeoverFailed)
	}
}
