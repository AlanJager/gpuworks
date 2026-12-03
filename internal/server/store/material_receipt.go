package store

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
)

type verifiedMaterialReceiptRecorder func(context.Context, ClusterIdentity, string, ClusterTransportMember, []MaterialRemoteReceipt) ([]ClusterTransportMember, error)

// RecordVerifiedMaterialRemoteReceipts records one group of files whose bytes
// were read back in full from one peer. It is this member's membership grant
// for the group: the grant, the check that the peer is still the exact
// admitted member, and the group's receipts commit in one replicated write
// between two live membership observations. A group whose files all have
// receipts already is still granted; it writes no row.
//
// Any failure rolls the transaction back. An attempt the database did not
// answer is repeated whole within the grant's budget, as a membership grant
// is; a commit whose answer was lost may then leave the receipts and one more
// grant, which is harmless: receipts are hints for planning, never proof of
// remote bytes or authority for a later operation.
func (s *Store) RecordVerifiedMaterialRemoteReceipts(ctx context.Context, expected ClusterIdentity, localKey string, peer ClusterTransportMember, receipts []MaterialRemoteReceipt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(receipts) == 0 {
		return nil
	}
	rows, err := normalizeMaterialRemoteReceipts(receipts)
	if err != nil {
		return err
	}
	if peer.ID == 0 || rows[0].MemberID != int64(peer.ID) {
		return errors.New("remote material receipts name another member than the verified peer")
	}
	if !validClusterDigest(expected.ClusterID, 16) || !validClusterDigest(expected.CAFingerprint, 32) || expected.Protocol != ClusterProtocolVersion {
		return ErrClusterIdentityConflict
	}
	if !validClusterDigest(localKey, 32) {
		return ErrClusterAdmissionRejected
	}
	ctx, cancel := context.WithTimeout(ctx, ClusterMembershipGrantTimeout)
	defer cancel()
	if s.verifiedMaterialReceipts == nil {
		return errors.New("live native cluster membership is unavailable")
	}
	members, err := s.verifiedMaterialReceipts(ctx, expected, localKey, peer, rows)
	// The member route reads the list of the latest grant between grants;
	// this grant refreshes it as a membership grant does.
	s.rememberConfirmedMembership(members, err)
	return err
}

func normalizeMaterialRemoteReceipts(receipts []MaterialRemoteReceipt) ([]MaterialRemoteReceipt, error) {
	// Upload readback groups use the existing legacy bound of 32 files.
	if len(receipts) > 32 {
		return nil, errors.New("remote material receipt batch exceeds upload readback bound")
	}
	member := receipts[0].MemberID
	rows := make([]MaterialRemoteReceipt, 0, len(receipts))
	seen := make(map[string]bool, len(receipts))
	now := time.Now().UTC()
	for _, receipt := range receipts {
		if !materialDigest(receipt.Digest) || member == 0 || receipt.MemberID != member || receipt.Bytes <= 0 || seen[receipt.Digest] {
			return nil, errors.New("remote material receipt batch requires distinct digests, one member, and positive sizes")
		}
		seen[receipt.Digest] = true
		rows = append(rows, MaterialRemoteReceipt{Digest: receipt.Digest, MemberID: member, Bytes: receipt.Bytes, RecordedAt: now})
	}
	return rows, nil
}

// recordMissingMaterialReceipts writes the group's receipts that are not
// recorded yet and reads the whole group back. A recorded receipt whose size
// differs from the group's fails the transaction.
func recordMissingMaterialReceipts(tx *gorm.DB, rows []MaterialRemoteReceipt) error {
	digests := make([]string, 0, len(rows))
	sizes := make(map[string]int64, len(rows))
	for _, row := range rows {
		digests = append(digests, row.Digest)
		sizes[row.Digest] = row.Bytes
	}
	read := func() ([]MaterialRemoteReceipt, error) {
		var existing []MaterialRemoteReceipt
		if err := tx.Where("member_id = ? AND digest IN ?", rows[0].MemberID, digests).Find(&existing).Error; err != nil {
			return nil, err
		}
		for _, row := range existing {
			if row.Bytes != sizes[row.Digest] {
				return nil, errors.New("remote material receipt contradicts recorded size")
			}
		}
		return existing, nil
	}
	existing, err := read()
	if err != nil {
		return err
	}
	present := make(map[string]bool, len(existing))
	for _, row := range existing {
		present[row.Digest] = true
	}
	missing := make([]MaterialRemoteReceipt, 0, len(rows))
	for _, row := range rows {
		if !present[row.Digest] {
			missing = append(missing, row)
		}
	}
	if len(missing) != 0 {
		if err := tx.Create(&missing).Error; err != nil {
			return err
		}
	}
	existing, err = read()
	if err != nil {
		return err
	}
	if len(existing) != len(rows) {
		return errors.New("remote material receipt batch is incomplete")
	}
	return nil
}
