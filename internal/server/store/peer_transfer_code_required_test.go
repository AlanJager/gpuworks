package store

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

// Every way a peer copy ends is a code with message as its English fallback
// (ADR 0067; ADR 0127 decision 5). The writers refuse an ending without one
// and leave the row as it was.
//
// go test ./internal/server/store -run '^TestPeerTransferEndingWithoutACodeIsRefused$' -count=1
func TestPeerTransferEndingWithoutACodeIsRefused(t *testing.T) {
	s := newTestStore(t)
	mf := &ModelFile{ModelID: 991, StorageID: s.DefaultLocalStorageID(), NodeID: 992, State: proto.MFSyncing, TransferID: "copy", Message: "copying"}
	if err := s.db.Create(mf).Error; err != nil {
		t.Fatal(err)
	}
	ref := FileRef{ModelID: mf.ModelID, StorageID: mf.StorageID, NodeID: mf.NodeID}
	if err := s.SetModelSyncDownloadRequiredCode(ref, "copy", "selected source is gone", ""); !errors.Is(err, ErrTransferErrorCodeRequired) {
		t.Fatalf("model ending without a code: err = %v, want ErrTransferErrorCodeRequired", err)
	}
	got, err := s.ModelFileByID(mf.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != proto.MFSyncing || got.TransferID != "copy" || got.Message != "copying" || got.TransferErrorCode != "" {
		t.Fatalf("refused model ending changed the row: %+v", got)
	}

	row := &ImageNode{ImageVersionID: 991, NodeID: 992, State: ImageStateSyncing, TransferID: "copy", Message: "copying"}
	if err := s.db.Create(row).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.FailImageSyncIfActiveCode(991, 992, "copy", "selected source is gone", ""); !errors.Is(err, ErrTransferErrorCodeRequired) {
		t.Fatalf("image ending without a code: err = %v, want ErrTransferErrorCodeRequired", err)
	}
	image, err := s.ImageNode(991, 992)
	if err != nil {
		t.Fatal(err)
	}
	if image.State != ImageStateSyncing || image.TransferID != "copy" || image.Message != "copying" || image.TransferErrorCode != "" {
		t.Fatalf("refused image ending changed the row: %+v", image)
	}
}
