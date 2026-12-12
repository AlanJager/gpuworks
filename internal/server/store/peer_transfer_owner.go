package store

import (
	"errors"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func addPeerTransferOwnership(db *gorm.DB) error {
	for _, model := range []any{&ModelFile{}, &ImageNode{}} {
		if db.Migrator().HasTable(model) && !db.Migrator().HasColumn(model, "TransferErrorCode") {
			if err := db.Migrator().AddColumn(model, "TransferErrorCode"); err != nil {
				return err
			}
		}
	}
	if db.Migrator().HasTable(&ImageNode{}) && !db.Migrator().HasColumn(&ImageNode{}, "LastTransferID") {
		return db.Migrator().AddColumn(&ImageNode{}, "LastTransferID")
	}
	return nil
}

// RestartModelSyncIfActive replaces only the attempt the caller still owns.
// An explicit rate includes zero (unlimited); archived rates are never guessed.
func (s *Store) RestartModelSyncIfActive(ref FileRef, oldID, nextID string, source uint, expected int64, rate ...int) (bool, error) {
	if oldID == "" || nextID == "" || oldID == nextID {
		return false, errors.New("distinct model sync attempt identities are required")
	}
	ref = s.resolveRef(ref)
	var row ModelFile
	if err := refQuery(s.db, ref).First(&row).Error; err != nil {
		return false, err
	}
	updates := map[string]any{"state": proto.MFSyncing, "acquisition": proto.ModelAcquirePeer, "transfer_id": nextID, "transfer_source_node_id": source, "downloaded": 0, "transferred_bytes": 0, "rate_bps": 0, "message": "", "transfer_error_code": ""}
	if expected > 0 {
		updates["size_bytes"] = expected
	}
	if len(rate) > 0 {
		if rate[0] < 0 {
			return false, errors.New("model sync rate must be nonnegative")
		}
		updates["rate_limit"] = rate[0]
	}
	res := s.db.Model(&ModelFile{}).Where("id = ? AND transfer_id = ? AND state IN ?", row.ID, oldID, []string{proto.MFSyncing, proto.MFFailed}).Updates(updates)
	if res.Error == nil && res.RowsAffected > 0 {
		s.publishModelFile(row.ID, proto.MFSyncing)
	}
	return res.RowsAffected > 0, res.Error
}

// ErrTransferErrorCodeRequired refuses a peer copy ending without a
// transfer_error_code: every ending is a code with message as its English
// fallback (ADR 0067).
var ErrTransferErrorCodeRequired = errors.New("a peer transfer ending needs a transfer_error_code")

// SetModelSyncDownloadRequiredCode parks an unfinished peer copy until the
// user retries or picks another source; code says why it ended.
func (s *Store) SetModelSyncDownloadRequiredCode(ref FileRef, id, message, code string) error {
	if code == "" {
		return ErrTransferErrorCodeRequired
	}
	ref = s.resolveRef(ref)
	var row ModelFile
	if err := refQuery(s.db, ref).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	q := s.db.Model(&ModelFile{}).Where("id = ? AND state NOT IN ?", row.ID, []string{proto.MFPresent, proto.MFRegistered, proto.MFDeleting, proto.MFCanceled})
	if id != "" {
		q = q.Where("transfer_id = ?", id)
	}
	updates := map[string]any{"state": proto.MFDownloadRequired, "acquisition": proto.ModelAcquirePeer, "rate_bps": 0, "last_rate_limit": gorm.Expr("CASE WHEN state = ? OR rate_limit > 0 THEN rate_limit ELSE last_rate_limit END", proto.MFSyncing), "rate_limit": 0, "message": message, "transfer_error_code": code}
	if code == proto.ErrorPeerTransferFailed {
		// The fallback says the server does not know why the copy ended; a
		// target that already reported its failure with a code does, and
		// its code and reason stay.
		known := proto.PeerTargetCauseCodes()
		updates["message"] = gorm.Expr("CASE WHEN state = ? AND transfer_error_code IN ? THEN message ELSE ? END", proto.MFFailed, known, message)
		updates["transfer_error_code"] = gorm.Expr("CASE WHEN state = ? AND transfer_error_code IN ? THEN transfer_error_code ELSE ? END", proto.MFFailed, known, code)
	}
	res := q.Updates(updates)
	if res.Error == nil && res.RowsAffected > 0 {
		s.publishModelFile(row.ID, proto.MFDownloadRequired)
	}
	return res.Error
}

// MarkModelSyncWaiting retains a temporarily busy attempt as an owned task.
func (s *Store) MarkModelSyncWaiting(ref FileRef, id, message, code string) (bool, error) {
	ref = s.resolveRef(ref)
	var row ModelFile
	if err := refQuery(s.db, ref).First(&row).Error; err != nil {
		return false, err
	}
	res := s.db.Model(&ModelFile{}).Where("id = ? AND transfer_id = ? AND state IN ?", row.ID, id, []string{proto.MFSyncing, proto.MFFailed}).Updates(map[string]any{"state": proto.MFSyncing, "message": message, "transfer_error_code": code, "rate_bps": 0})
	if res.Error == nil && res.RowsAffected > 0 {
		s.publishModelFile(row.ID, proto.MFSyncing)
	}
	return res.RowsAffected > 0, res.Error
}

// FailImageSyncIfActiveCode fails the peer image copy id if it is still the
// row's syncing attempt; code says why it ended. A code the source gave for
// a failure of its own copy (proto.IsPeerSourceErrorCode) also replaces what
// the target reported of the same attempt when all the target knew was that
// the archive stopped arriving: the source's failure is why it stopped, and
// which of the two reaches the server first is not decided by either.
func (s *Store) FailImageSyncIfActiveCode(imageID, nodeID uint, id, message, code string) error {
	if code == "" {
		return ErrTransferErrorCodeRequired
	}
	res := s.db.Model(&ImageNode{}).Where("image_version_id = ? AND node_id = ? AND state = ? AND transfer_id = ?", imageID, nodeID, ImageStateSyncing, id).Updates(map[string]any{"state": ImageStateFailed, "last_transfer_id": gorm.Expr("CASE WHEN COALESCE(transfer_id, '') <> '' THEN transfer_id ELSE last_transfer_id END"), "transfer_id": "", "rate_bps": 0, "last_rate_limit_kib": gorm.Expr("rate_limit_kib"), "rate_limit_kib": 0, "message": message, "transfer_error_code": code})
	if res.Error == nil && res.RowsAffected == 0 && id != "" && proto.IsPeerSourceErrorCode(code) {
		res = s.db.Model(&ImageNode{}).
			Where("image_version_id = ? AND node_id = ? AND state = ? AND COALESCE(transfer_id, '') = '' AND last_transfer_id = ? AND source = ? AND transfer_error_code IN ?",
				imageID, nodeID, ImageStateFailed, id, "peer", []string{proto.ErrorPeerReceiveInterrupted, proto.ErrorPeerTransferFailed}).
			Updates(map[string]any{"message": message, "transfer_error_code": code})
	}
	if res.Error == nil && res.RowsAffected > 0 {
		s.Bus.PublishChange("image", uintKey(imageID), "node")
	}
	return res.Error
}

// CancelImageNodeTransferIfActive fails one in-flight attempt for an operator
// stop. code is carried in transfer_error_code: a peer attempt is marked
// PEER_TRANSFER_CANCELED so the receiver's own report of the load the stop
// killed cannot replace the reason (see ApplyImageNodeStatus).
func (s *Store) CancelImageNodeTransferIfActive(imageID, nodeID uint, id, message, code string) (bool, error) {
	res := s.db.Model(&ImageNode{}).Where("image_version_id = ? AND node_id = ? AND transfer_id = ? AND state IN ?", imageID, nodeID, id, []string{ImageStatePulling, ImageStateSyncing}).Updates(map[string]any{"state": ImageStateFailed, "last_transfer_id": gorm.Expr("CASE WHEN COALESCE(transfer_id, '') <> '' THEN transfer_id ELSE last_transfer_id END"), "transfer_id": "", "rate_bps": 0, "last_rate_limit_kib": gorm.Expr("rate_limit_kib"), "rate_limit_kib": 0, "message": message, "transfer_error_code": code})
	if res.Error == nil && res.RowsAffected > 0 {
		s.Bus.PublishChange("image", uintKey(imageID), "node")
	}
	return res.RowsAffected > 0, res.Error
}

func (s *Store) RestartImageSyncIfActive(imageID, nodeID uint, oldID, nextID string, source uint, size, rate int64) (bool, error) {
	if oldID == "" || nextID == "" || oldID == nextID || rate < 0 {
		return false, errors.New("valid image attempt identities and rate are required")
	}
	res := s.db.Model(&ImageNode{}).Where("image_version_id = ? AND node_id = ? AND transfer_id = ? AND state = ?", imageID, nodeID, oldID, ImageStateSyncing).Updates(map[string]any{"transfer_id": nextID, "source_node_id": source, "source": "peer", "size_bytes": size, "transferred_bytes": 0, "rate_bps": 0, "rate_limit_kib": rate, "message": "", "transfer_error_code": ""})
	if res.Error == nil && res.RowsAffected > 0 {
		s.Bus.PublishChange("image", uintKey(imageID), "node")
	}
	return res.RowsAffected > 0, res.Error
}

// MarkImageSyncWaiting runs before stopping a capacity-rejected receiver, so
// its final failure report cannot turn a temporary wait into a failed source.
func (s *Store) MarkImageSyncWaiting(imageID, nodeID uint, id, message, code string) (bool, error) {
	res := s.db.Model(&ImageNode{}).Where("image_version_id = ? AND node_id = ? AND state = ? AND transfer_id = ?", imageID, nodeID, ImageStateSyncing, id).Updates(map[string]any{"message": message, "transfer_error_code": code, "rate_bps": 0})
	if res.Error == nil && res.RowsAffected > 0 {
		s.Bus.PublishChange("image", uintKey(imageID), "node")
	}
	return res.RowsAffected > 0, res.Error
}

// peerTargetFailureCode is the code a peer copy's failure report from its
// target records: the target's own (proto.IsPeerTargetErrorCode), or
// PEER_TRANSFER_FAILED for a code the target cannot give or this server does
// not know, with the report's message as its reason.
func peerTargetFailureCode(reported string) string {
	switch {
	case reported == "":
		return uncodedPeerFailureReportCode()
	case proto.IsPeerTargetErrorCode(reported):
		return reported
	default:
		return proto.ErrorPeerTransferFailed
	}
}

// uncodedPeerFailureReportCode is the code of a peer copy's failure report
// that carries none: the target is an agent from before targets coded their
// failures, and the copy records PEER_TRANSFER_FAILED with the report's
// message as its reason.
//
// compat: until v26.12 agents that report a peer copy's failure without transfer_error_code
func uncodedPeerFailureReportCode() string { return proto.ErrorPeerTransferFailed }

// peerTargetReportReplaces reports whether a peer copy's failure report from
// its target replaces the row's code: no code, the fallback
// PEER_TRANSFER_FAILED, PEER_TARGET_UNCONFIRMED (the target had not
// reported), a remount the copy was parked for, and the target's own earlier
// code give way. A code the server knows (PEER_SOURCE_DISCONNECTED, a cancel,
// a busy relay) stays the outcome.
func peerTargetReportReplaces(current string) bool {
	return current == "" || current == proto.ErrorPeerTransferFailed || current == messages.ErrorPeerTargetUnconfirmed ||
		current == proto.ErrorStorageRemounting || proto.IsPeerTargetErrorCode(current)
}
