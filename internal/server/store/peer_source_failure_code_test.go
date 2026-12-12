package store

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

// A peer copy whose source could not read its own copy ends with the
// source's code and reason, whichever reaches the server first: the source's
// refusal, or the target's report that the archive stopped arriving (which is
// all the target can know of it). GWKS-1060.
//
// go test ./internal/server/store -run '^TestTheSourcesOwnFailureIsTheCopysOutcomeInEitherOrder$' -count=1
func TestTheSourcesOwnFailureIsTheCopysOutcomeInEitherOrder(t *testing.T) {
	const sourceReason = "send peer image archive: stream model archive: docker save: exit status 1"
	interrupted := proto.ImageNodeStatus{State: ImageStateFailed, TransferID: "attempt-1", Source: "peer", Message: "the archive stopped arriving", TransferErrorCode: proto.ErrorPeerReceiveInterrupted}
	for _, code := range []string{proto.ErrorPeerSourceReadFailed, proto.ErrorPeerSourceUnavailable} {
		t.Run("image, source first, "+code, func(t *testing.T) {
			s, imageID, nodeID := cancelReportStore(t)
			if err := s.FailImageSyncIfActiveCode(imageID, nodeID, "attempt-1", sourceReason, code); err != nil {
				t.Fatal(err)
			}
			if err := s.ApplyImageNodeStatus(imageID, nodeID, interrupted); err != nil {
				t.Fatal(err)
			}
			if row := imageRowAfter(t, s, imageID, nodeID); row.State != ImageStateFailed || row.TransferErrorCode != code || row.Message != sourceReason {
				t.Fatalf("row = state %q code %q message %q, want failed with the source's code and reason", row.State, row.TransferErrorCode, row.Message)
			}
		})
		t.Run("image, target first, "+code, func(t *testing.T) {
			s, imageID, nodeID := cancelReportStore(t)
			if err := s.ApplyImageNodeStatus(imageID, nodeID, interrupted); err != nil {
				t.Fatal(err)
			}
			if err := s.FailImageSyncIfActiveCode(imageID, nodeID, "attempt-1", sourceReason, code); err != nil {
				t.Fatal(err)
			}
			row := imageRowAfter(t, s, imageID, nodeID)
			if row.State != ImageStateFailed || row.TransferErrorCode != code || row.Message != sourceReason {
				t.Fatalf("row = state %q code %q message %q, want failed with the source's code and reason", row.State, row.TransferErrorCode, row.Message)
			}
			if row.TransferID != "" || row.LastTransferID != "attempt-1" {
				t.Fatalf("row = transfer %q last %q, want the finished attempt kept for a retry", row.TransferID, row.LastTransferID)
			}
		})
		t.Run("model, target first, "+code, func(t *testing.T) {
			s, mf := peerModelRow(t)
			if err := s.UpdateModelFileStatus(992, proto.ModelFileStatus{Key: ModelFileKey(mf.ID), State: proto.MFFailed, TransferID: "copy", Acquisition: proto.ModelAcquirePeer, Message: "the archive stopped arriving", TransferErrorCode: proto.ErrorPeerReceiveInterrupted}); err != nil {
				t.Fatal(err)
			}
			ref := FileRef{ModelID: mf.ModelID, StorageID: mf.StorageID, NodeID: mf.NodeID}
			if err := s.SetModelSyncDownloadRequiredCode(ref, "copy", sourceReason, code); err != nil {
				t.Fatal(err)
			}
			if got := modelRowAfter(t, s, mf); got.State != proto.MFDownloadRequired || got.TransferErrorCode != code || got.Message != sourceReason {
				t.Fatalf("row = state %q code %q message %q, want download_required with the source's code and reason", got.State, got.TransferErrorCode, got.Message)
			}
		})
		t.Run("model, source first, "+code, func(t *testing.T) {
			s, mf := peerModelRow(t)
			ref := FileRef{ModelID: mf.ModelID, StorageID: mf.StorageID, NodeID: mf.NodeID}
			if err := s.SetModelSyncDownloadRequiredCode(ref, "copy", sourceReason, code); err != nil {
				t.Fatal(err)
			}
			if err := s.UpdateModelFileStatus(992, proto.ModelFileStatus{Key: ModelFileKey(mf.ID), State: proto.MFFailed, TransferID: "copy", Acquisition: proto.ModelAcquirePeer, Message: "the archive stopped arriving", TransferErrorCode: proto.ErrorPeerReceiveInterrupted}); err != nil {
				t.Fatal(err)
			}
			if got := modelRowAfter(t, s, mf); got.TransferErrorCode != code || got.Message != sourceReason {
				t.Fatalf("row = code %q message %q, want the source's code and reason", got.TransferErrorCode, got.Message)
			}
		})
	}
}

// The source's code replaces a finished image row only where it explains
// it: the same attempt, ended by a target that knew no cause. A cause the
// target knows, another attempt, an image that is present, and a server
// outcome that is not the source's all leave the row as it is.
//
// go test ./internal/server/store -run '^TestTheSourcesCodeReplacesOnlyTheReportItExplains$' -count=1
func TestTheSourcesCodeReplacesOnlyTheReportItExplains(t *testing.T) {
	const sourceReason = "docker save: exit status 1"
	t.Run("a cause the target knows stays", func(t *testing.T) {
		s, imageID, nodeID := cancelReportStore(t)
		if err := s.ApplyImageNodeStatus(imageID, nodeID, proto.ImageNodeStatus{State: ImageStateFailed, TransferID: "attempt-1", Source: "peer", Message: "no space left on device", TransferErrorCode: proto.ErrorPeerTargetDiskFull}); err != nil {
			t.Fatal(err)
		}
		if err := s.FailImageSyncIfActiveCode(imageID, nodeID, "attempt-1", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
			t.Fatal(err)
		}
		if row := imageRowAfter(t, s, imageID, nodeID); row.TransferErrorCode != proto.ErrorPeerTargetDiskFull || row.Message != "no space left on device" {
			t.Fatalf("row = code %q message %q, want the target's disk-full report kept", row.TransferErrorCode, row.Message)
		}
	})
	t.Run("another attempt stays", func(t *testing.T) {
		s, imageID, nodeID := cancelReportStore(t)
		if err := s.ApplyImageNodeStatus(imageID, nodeID, proto.ImageNodeStatus{State: ImageStateFailed, TransferID: "attempt-1", Source: "peer", Message: "the archive stopped arriving", TransferErrorCode: proto.ErrorPeerReceiveInterrupted}); err != nil {
			t.Fatal(err)
		}
		if err := s.FailImageSyncIfActiveCode(imageID, nodeID, "attempt-0", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
			t.Fatal(err)
		}
		if row := imageRowAfter(t, s, imageID, nodeID); row.TransferErrorCode != proto.ErrorPeerReceiveInterrupted {
			t.Fatalf("code = %q, want the later attempt's report kept", row.TransferErrorCode)
		}
	})
	t.Run("an image that arrived stays present", func(t *testing.T) {
		s, imageID, nodeID := cancelReportStore(t)
		if err := s.ApplyImageNodeStatus(imageID, nodeID, proto.ImageNodeStatus{State: ImageStatePresent, TransferID: "attempt-1", Source: "peer"}); err != nil {
			t.Fatal(err)
		}
		if err := s.FailImageSyncIfActiveCode(imageID, nodeID, "attempt-1", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
			t.Fatal(err)
		}
		if row := imageRowAfter(t, s, imageID, nodeID); row.State != ImageStatePresent || row.TransferErrorCode != "" {
			t.Fatalf("row = state %q code %q, want present without a code", row.State, row.TransferErrorCode)
		}
	})
	t.Run("a server outcome that is not the source's does not rewrite a finished row", func(t *testing.T) {
		s, imageID, nodeID := cancelReportStore(t)
		if err := s.ApplyImageNodeStatus(imageID, nodeID, proto.ImageNodeStatus{State: ImageStateFailed, TransferID: "attempt-1", Source: "peer", Message: "the archive stopped arriving", TransferErrorCode: proto.ErrorPeerReceiveInterrupted}); err != nil {
			t.Fatal(err)
		}
		if err := s.FailImageSyncIfActiveCode(imageID, nodeID, "attempt-1", "target did not confirm", "PEER_TARGET_UNCONFIRMED"); err != nil {
			t.Fatal(err)
		}
		if row := imageRowAfter(t, s, imageID, nodeID); row.TransferErrorCode != proto.ErrorPeerReceiveInterrupted {
			t.Fatalf("code = %q, want the target's report kept", row.TransferErrorCode)
		}
	})
}
