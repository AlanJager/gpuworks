package store

import (
	"context"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// The retention trim of the audit events (ADR 0104 decision 6), done as the
// instance events' (event_retention.go): a batch of at most
// auditTrimBatch rows per write transaction, the rows to delete chosen on the
// read pool, the next batch only after waiting writes had their turn, and a
// stop between batches once the context ends. So the chain only ever gets
// shorter at its old end, rows go strictly by id from the oldest, and the
// trim stops at the first row not yet expired: a row the wall clock dated
// back waits for the rows before it. Each batch appends, in its own
// transaction, an anchor (audit.trim, a system event of the retention
// source in the default tenant) whose object is the last row it deleted and
// whose anchor_hash is that row's hash: verification after a trim starts
// there (VerifyAuditChain). The chain head is never deleted, so the ids go
// on from it. The trim is whole-installation maintenance and reads and
// deletes through the cross-tenant handle.

// auditTrimBatch is how many events one trim transaction deletes at most.
// A test lowers it.
var auditTrimBatch = 200

// DefaultAuditDays is how many days of audit events a new installation keeps.
const DefaultAuditDays = 180

// auditTrimRow is what the trim reads of a row.
type auditTrimRow struct {
	ID   uint64
	At   int64
	Hash []byte
}

// TrimAuditEvents deletes the audit events appended before cutoff, oldest
// first, a batch per transaction, each with its anchor, and returns how many
// it deleted. It stops between batches once ctx ends, returning what it
// deleted so far and ctx's error; the next run goes on from there.
func (s *Store) TrimAuditEvents(ctx context.Context, cutoff time.Time) (int64, error) {
	var deleted int64
	limit := cutoff.UTC().UnixMilli()
	for {
		if err := ctx.Err(); err != nil {
			return deleted, err
		}
		var rows []auditTrimRow
		if err := acrossTenants(s.reader().WithContext(ctx)).auditEvents().Select("id", "at", "hash").
			Order("id ASC").Limit(auditTrimBatch).Find(&rows).Error; err != nil {
			return deleted, err
		}
		n := 0
		for n < len(rows) && rows[n].At < limit {
			n++
		}
		if n == 0 {
			return deleted, nil
		}
		got, err := s.trimAuditBatch(ctx, rows[0].ID, rows[n-1])
		deleted += got
		if err != nil || got == 0 {
			return deleted, err
		}
		s.batchDone(got)
		if n < len(rows) || len(rows) < auditTrimBatch {
			return deleted, nil
		}
	}
}

// trimAuditBatch deletes the rows first..last.ID and appends their anchor,
// in one write transaction; the chain head is kept. It returns how many rows
// it deleted: none when only the head was in the range.
func (s *Store) trimAuditBatch(ctx context.Context, first uint64, last auditTrimRow) (int64, error) {
	var deleted int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		head, ok, err := readAuditChainHead(tx)
		if err != nil || !ok {
			return err
		}
		if last.ID >= head.ID {
			// The head stays: the next row's id is its id plus one.
			if head.ID <= first {
				return nil
			}
			var below []auditTrimRow
			if err := acrossTenants(tx).auditEvents().Select("id", "at", "hash").Where("id = ?", head.ID-1).Find(&below).Error; err != nil || len(below) == 0 {
				return err
			}
			last = below[0]
		}
		res := acrossTenants(tx).auditEvents().Where("id >= ? AND id <= ?", first, last.ID).Delete(&AuditEvent{})
		if res.Error != nil {
			return res.Error
		}
		deleted = res.RowsAffected
		if deleted == 0 {
			return nil
		}
		a := SystemAudit(AuditSourceRetention, auth.AuditTrim)
		row := a.row(AuditObject{Kind: AuditObjectAuditEvent, ID: AuditObjectIDOf(last.ID)}, AuditResultOK, "")
		row.AnchorHash = last.Hash
		return appendAuditEvent(tx, s, row)
	})
	if err != nil {
		return 0, err
	}
	if deleted > 0 {
		s.publishAuditEvents(DefaultTenantID)
	}
	return deleted, nil
}

// AuditObjectIDOf is the text of a 64-bit object id (an audit event's).
func AuditObjectIDOf(id uint64) string { return AuditObjectID(uint(id)) }

// AuditEventStats is how many audit events the table holds and an estimate
// of their bytes (ADR 0104 decision 6, the retention status).
type AuditEventStats struct {
	Rows int64
	// EstimatedBytes is the rows times the mean size of the newest rows'
	// columns; the indexes are not counted.
	EstimatedBytes int64
	// OldestAt is when the oldest row was appended; zero without rows.
	OldestAt time.Time
}

// auditStatsSample is how many of the newest rows the size estimate
// averages.
const auditStatsSample = 200

// AuditEventStats reads the table's size on the read pool without walking
// it: ids are given without gaps (the head's plus one) and only the trim
// deletes rows, from the oldest by id, so the rows are the ids from the
// oldest to the head; a row deleted outside the server would make the count
// high, which verification reports anyway. The bytes are estimated from the
// newest rows.
func (s *Store) AuditEventStats(ctx context.Context) (AuditEventStats, error) {
	var out AuditEventStats
	db := s.reader().WithContext(ctx)
	var oldest, head []auditTrimRow
	if err := acrossTenants(db).auditEvents().Select("id", "at").Order("id ASC").Limit(1).Find(&oldest).Error; err != nil || len(oldest) == 0 {
		return out, err
	}
	if err := acrossTenants(db).auditEvents().Select("id", "at").Order("id DESC").Limit(1).Find(&head).Error; err != nil || len(head) == 0 {
		return out, err
	}
	out.Rows = int64(head[0].ID-oldest[0].ID) + 1
	out.OldestAt = time.UnixMilli(oldest[0].At).UTC()
	var sizes []int64
	if err := acrossTenants(db).auditEvents().Select(auditRowSizeExpr).Order("id DESC").Limit(auditStatsSample).Pluck("size", &sizes).Error; err != nil {
		return out, err
	}
	var total int64
	for _, n := range sizes {
		total += n
	}
	if len(sizes) > 0 {
		out.EstimatedBytes = total * out.Rows / int64(len(sizes))
	}
	return out, nil
}

// auditRowSizeExpr is a row's size: its text and blob columns' bytes and 8
// for each integer column.
const auditRowSizeExpr = "(40 + length(CAST(actor_kind AS BLOB)) + length(CAST(actor_name AS BLOB)) + " +
	"COALESCE(length(CAST(on_behalf_of AS BLOB)), 0) + length(CAST(action AS BLOB)) + COALESCE(length(CAST(object_kind AS BLOB)), 0) + " +
	"COALESCE(length(CAST(object_id AS BLOB)), 0) + COALESCE(length(CAST(object_name AS BLOB)), 0) + length(CAST(result AS BLOB)) + " +
	"COALESCE(length(CAST(code AS BLOB)), 0) + COALESCE(length(CAST(request_id AS BLOB)), 0) + COALESCE(length(CAST(client_addr AS BLOB)), 0) + " +
	"COALESCE(length(CAST(peer_addr AS BLOB)), 0) + COALESCE(length(CAST(credential_ref AS BLOB)), 0) + 64 + COALESCE(length(anchor_hash), 0)) AS size"
