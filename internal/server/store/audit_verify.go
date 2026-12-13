package store

import (
	"bytes"
	"context"
	"strconv"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// AuditChainLink names a row of the chain by its id and hash: the head a
// verification reports, and the cursor it continues after.
type AuditChainLink struct {
	ID   uint64
	Hash []byte
}

// AuditChainCheck is the result of verifying (part of) the chain (ADR 0104
// decision 10).
type AuditChainCheck struct {
	// Checked is how many rows were rehashed.
	Checked int64
	// Start is the first row checked, Last the last one: the cursor of the
	// next call, and the head when Done.
	Start, Last *AuditChainLink
	// Done reports that the check reached the head of the chain.
	Done bool
	// Broken is the first row that does not link, when one was met: its
	// prev_hash is not the previous row's (or the anchor's) hash, or its
	// recomputed hash is not the stored one. A break is the verification's
	// finding, not an error.
	Broken *messages.ProductError
	// BrokenID is the id of the broken row.
	BrokenID uint64
	// OldestAt is when the oldest remaining row was appended; LatestAnchorAt
	// when the latest trim anchor was. Set when the table has rows; the
	// anchor's when it has one. Compared with audit_days they show whether
	// rows went missing at the old end, which the chain itself cannot show.
	OldestAt, LatestAnchorAt *time.Time
}

// AuditVerifyMaxRows is the most rows one call of VerifyAuditChain checks.
const AuditVerifyMaxRows = 100_000

// auditVerifyPage is how many rows one read of a verification takes.
const auditVerifyPage = 500

// auditChainRow is what verification reads of a row: all of it.
type auditChainRow = AuditEvent

// VerifyAuditChain rechecks at most limit rows of the chain, on the read pool
// (ADR 0104 decision 10). It starts after the cursor after, or, without
// one or once the cursor's row has been trimmed since, at the oldest row:
// that row's prev_hash must be 32 zero bytes when it is the first row ever
// (id 1), and otherwise the anchor_hash of the anchor the trim left for the
// row before it. Each later row's prev_hash must be the previous row's hash,
// and every row's recomputed hash its stored one. It stops at the first row
// that breaks, reporting AUDIT_CHAIN_BROKEN with its id.
func (s *Store) VerifyAuditChain(ctx context.Context, after *AuditChainLink, limit int) (AuditChainCheck, error) {
	var out AuditChainCheck
	if limit <= 0 || limit > AuditVerifyMaxRows {
		limit = AuditVerifyMaxRows
	}
	db := acrossTenants(s.reader().WithContext(ctx))
	var oldest []auditChainRow
	if err := db.auditEvents().Order("id ASC").Limit(1).Find(&oldest).Error; err != nil {
		return out, err
	}
	if len(oldest) == 0 {
		out.Done = true
		return out, nil
	}
	at := time.UnixMilli(oldest[0].At).UTC()
	out.OldestAt = &at
	if t, ok, err := s.latestAuditAnchorAt(ctx); err != nil {
		return out, err
	} else if ok {
		out.LatestAnchorAt = &t
	}
	var startAfter uint64
	var expect []byte
	switch {
	case after != nil && oldest[0].ID <= after.ID:
		startAfter, expect = after.ID, after.Hash
	case oldest[0].ID == 1:
		startAfter, expect = 0, auditZeroHash
	default:
		anchor, ok, err := s.auditAnchorBefore(ctx, oldest[0].ID)
		if err != nil {
			return out, err
		}
		if !ok {
			out.broken(oldest[0].ID)
			return out, nil
		}
		startAfter, expect = oldest[0].ID-1, anchor
	}
	for out.Checked < int64(limit) {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		page := min(auditVerifyPage, limit-int(out.Checked))
		var rows []auditChainRow
		if err := acrossTenants(s.reader().WithContext(ctx)).auditEvents().Where("id > ?", startAfter).Order("id ASC").Limit(page).Find(&rows).Error; err != nil {
			return out, err
		}
		for i := range rows {
			row := &rows[i]
			if !auditRowLinks(row, expect) {
				out.broken(row.ID)
				return out, nil
			}
			link := &AuditChainLink{ID: row.ID, Hash: row.Hash}
			if out.Start == nil {
				out.Start = link
			}
			out.Last, out.Checked, expect, startAfter = link, out.Checked+1, row.Hash, row.ID
		}
		if len(rows) < page {
			out.Done = true
			break
		}
	}
	return out, nil
}

func (c *AuditChainCheck) broken(id uint64) {
	c.BrokenID = id
	c.Broken = messages.AuditChainBroken(id)
}

// auditAnchorBefore reads the anchor_hash of the anchor the trim left for
// the row before oldest: the anchor whose object is row oldest-1. Anchors
// are in the default tenant, so the read is one lookup on the
// (tenant_id, object_kind, object_id, at) index.
func (s *Store) auditAnchorBefore(ctx context.Context, oldest uint64) ([]byte, bool, error) {
	var anchors []AuditEvent
	err := s.InTenant(DefaultTenantID).auditEvents(s.InTenant(DefaultTenantID).reader().WithContext(ctx)).
		Where("object_kind = ? AND object_id = ? AND action = ?", AuditObjectAuditEvent, strconv.FormatUint(oldest-1, 10), auditTrimAction).
		Order("at DESC").Limit(1).Find(&anchors).Error
	if err != nil || len(anchors) == 0 {
		return nil, false, err
	}
	return anchors[0].AnchorHash, true, nil
}

// latestAuditAnchorAt reads when the latest trim anchor was appended, on the
// (tenant_id, action, at) index.
func (s *Store) latestAuditAnchorAt(ctx context.Context) (time.Time, bool, error) {
	var ats []int64
	t := s.InTenant(DefaultTenantID)
	err := t.auditEvents(t.reader().WithContext(ctx)).Where("action = ?", auditTrimAction).
		Order("at DESC").Limit(1).Pluck("at", &ats).Error
	if err != nil || len(ats) == 0 {
		return time.Time{}, false, err
	}
	return time.UnixMilli(ats[0]).UTC(), true, nil
}

// AuditObjectAuditEvent is the object kind of an audit event itself: the
// row a trim anchor names, and the row a verification starts at.
const AuditObjectAuditEvent = "audit_event"

// auditRowLinks reports whether row links to the chain: its prev_hash is
// expect and its hash is what its contents hash to. A row this build cannot
// hash (a hash version it does not know, errAuditHashVersion) does not link:
// verification reports it as the break it finds there, the same finding as
// a changed row, rather than failing.
func auditRowLinks(row *AuditEvent, expect []byte) bool {
	if !bytes.Equal(row.PrevHash, expect) {
		return false
	}
	sum, err := auditLinkHash(row.PrevHash, row)
	return err == nil && bytes.Equal(sum, row.Hash)
}
