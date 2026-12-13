package store

import (
	"bytes"
	"context"
	"strconv"
	"time"

	"gorm.io/gorm"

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
//
// Its reads are separate statements, never one transaction: on a
// replicated database a transaction, read-only or not, waits for and holds
// the one writer slot, and a verification of 100,000 rows would stop every
// write meanwhile. A trim may therefore delete rows between two reads. Ids
// are given without gaps, so a page that does not start at the next id says
// rows went missing in between; when the oldest remaining row is then past
// the position reached, a trim took them, and the verification starts again
// from the anchor it left. Only a gap the trim does not explain is a break.
func (s *Store) VerifyAuditChain(ctx context.Context, after *AuditChainLink, limit int) (AuditChainCheck, error) {
	return verifyAuditChainIn(ctx, s.reader().WithContext(ctx), after, limit)
}

// auditVerifyRestarts bounds how often one verification starts again behind
// a trim; a trim that outruns it that often is a trim of a chain shorter
// than one batch per page, which the next call verifies.
const auditVerifyRestarts = 8

// verifyAuditChainIn is VerifyAuditChain's reads in db.
func verifyAuditChainIn(ctx context.Context, db *gorm.DB, after *AuditChainLink, limit int) (AuditChainCheck, error) {
	var out AuditChainCheck
	if limit <= 0 || limit > AuditVerifyMaxRows {
		limit = AuditVerifyMaxRows
	}
	if t, ok, err := latestAuditAnchorAt(db); err != nil {
		return out, err
	} else if ok {
		out.LatestAnchorAt = &t
	}
	startAfter, expect, oldest, ok, err := auditVerifyStart(db, after, &out)
	if err != nil || !ok {
		return out, err
	}
	at := time.UnixMilli(oldest.At).UTC()
	out.OldestAt = &at
	restarts := 0
	for out.Checked < int64(limit) {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		page := min(auditVerifyPage, limit-int(out.Checked))
		var rows []auditChainRow
		if err := acrossTenants(db).auditEvents().Where("id > ?", startAfter).Order("id ASC").Limit(page).Find(&rows).Error; err != nil {
			return out, err
		}
		for i := range rows {
			row := &rows[i]
			if row.ID != startAfter+1 {
				// Rows went missing since the last read: a trim, if the
				// oldest remaining row is now past them; otherwise a break.
				var now []auditChainRow
				if err := acrossTenants(db).auditEvents().Select("id").Order("id ASC").Limit(1).Find(&now).Error; err != nil {
					return out, err
				}
				if len(now) == 0 || now[0].ID <= startAfter+1 || restarts >= auditVerifyRestarts {
					out.broken(row.ID)
					return out, nil
				}
				restarts++
				var ok bool
				if startAfter, expect, oldest, ok, err = auditVerifyStart(db, nil, &out); err != nil || !ok {
					return out, err
				}
				at := time.UnixMilli(oldest.At).UTC()
				out.OldestAt = &at
				break
			}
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
		if len(rows) < page && (len(rows) == 0 || rows[len(rows)-1].ID == startAfter) {
			out.Done = true
			break
		}
	}
	return out, nil
}

// auditVerifyStart is where a verification starts: after the cursor after
// while its row is still there, else after the row before the oldest
// remaining one, expecting 32 zero bytes for the first row ever and the
// anchor's hash otherwise. ok is false when there is nothing to check (out
// is then done) or the start is already broken (out says where).
func auditVerifyStart(db *gorm.DB, after *AuditChainLink, out *AuditChainCheck) (startAfter uint64, expect []byte, oldest auditChainRow, ok bool, err error) {
	var rows []auditChainRow
	if err := acrossTenants(db).auditEvents().Order("id ASC").Limit(1).Find(&rows).Error; err != nil {
		return 0, nil, oldest, false, err
	}
	if len(rows) == 0 {
		out.Done = true
		return 0, nil, oldest, false, nil
	}
	oldest = rows[0]
	switch {
	case after != nil && oldest.ID <= after.ID:
		return after.ID, after.Hash, oldest, true, nil
	case oldest.ID == 1:
		return 0, auditZeroHash, oldest, true, nil
	}
	anchor, found, err := auditAnchorBefore(db, oldest.ID)
	if err != nil {
		return 0, nil, oldest, false, err
	}
	if !found {
		out.broken(oldest.ID)
		return 0, nil, oldest, false, nil
	}
	return oldest.ID - 1, anchor, oldest, true, nil
}

func (c *AuditChainCheck) broken(id uint64) {
	c.BrokenID = id
	c.Broken = messages.AuditChainBroken(id)
}

// auditAnchorBefore reads the anchor_hash of the anchor the trim left for
// the row before oldest: the anchor whose object is row oldest-1. Anchors
// are in the default tenant, so the read is one lookup on the
// (tenant_id, object_kind, object_id, at) index.
func auditAnchorBefore(db *gorm.DB, oldest uint64) ([]byte, bool, error) {
	var anchors []AuditEvent
	t := TenantStore{id: DefaultTenantID}
	err := t.auditEvents(t.mark(db)).
		Where("object_kind = ? AND object_id = ? AND action = ?", AuditObjectAuditEvent, strconv.FormatUint(oldest-1, 10), auditTrimAction).
		Order("at DESC").Limit(1).Find(&anchors).Error
	if err != nil || len(anchors) == 0 {
		return nil, false, err
	}
	return anchors[0].AnchorHash, true, nil
}

// latestAuditAnchorAt reads when the latest trim anchor was appended, on the
// (tenant_id, action, at) index.
func latestAuditAnchorAt(db *gorm.DB) (time.Time, bool, error) {
	var ats []int64
	t := TenantStore{id: DefaultTenantID}
	err := t.auditEvents(t.mark(db)).Where("action = ?", auditTrimAction).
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
