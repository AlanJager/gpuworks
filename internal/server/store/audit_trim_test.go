package store

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// appendAuditAt appends n events dated at, at+1ms, ... in their own
// transactions.
func appendAuditAt(t *testing.T, s *Store, at time.Time, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		row := &AuditEvent{TenantID: DefaultTenantID, At: at.Add(time.Duration(i) * time.Millisecond).UnixMilli(), ActorKind: AuditActorSystem,
			ActorName: AuditSourceSeed, Action: "nodes.update", Result: AuditResultOK}
		if err := s.db.Transaction(func(tx *gorm.DB) error { return appendAuditEvent(tx, s, row) }); err != nil {
			t.Fatal(err)
		}
	}
}

// The trim deletes the expired rows oldest first, a batch per transaction,
// each batch leaving an anchor that names its last deleted row and carries
// that row's hash; the rest of the chain verifies from the latest anchor.
func TestAuditTrimLeavesAnchorsAndTheChainVerifies(t *testing.T) {
	old := auditTrimBatch
	auditTrimBatch = 4
	t.Cleanup(func() { auditTrimBatch = old })
	s := newTestStore(t)
	past := time.Now().Add(-400 * 24 * time.Hour)
	appendAuditAt(t, s, past, 10)
	recent := time.Now().Add(-time.Hour)
	appendAuditAt(t, s, recent, 3)
	before := storedAudit(t, s)
	var batches []int64
	s.eventRetentionBatchHook = func(n int64) { batches = append(batches, n) }
	deleted, err := s.TrimAuditEvents(context.Background(), time.Now().Add(-180*24*time.Hour))
	if err != nil || deleted != 10 {
		t.Fatalf("deleted %d err %v, want the 10 old rows", deleted, err)
	}
	if len(batches) != 3 || batches[0] != 4 || batches[2] != 2 {
		t.Fatalf("batches %v, want 4, 4, 2", batches)
	}
	rows := storedAudit(t, s)
	var anchors []AuditEvent
	for _, r := range rows {
		if r.Action == auditTrimAction {
			anchors = append(anchors, r)
		}
	}
	if len(anchors) != 3 {
		t.Fatalf("%d anchors, want one per batch", len(anchors))
	}
	last := anchors[2]
	if deref(last.ObjectKind) != AuditObjectAuditEvent || deref(last.ObjectID) != "10" || !bytes.Equal(last.AnchorHash, before[9].Hash) ||
		last.ActorKind != AuditActorSystem || last.ActorName != AuditSourceRetention || last.TenantID != DefaultTenantID {
		t.Fatalf("last anchor %+v", last)
	}
	got := verifyAll(t, s)
	if got.Broken != nil || got.LatestAnchorAt == nil || got.OldestAt == nil {
		t.Fatalf("verify after the trim = %+v (broken %v)", got, got.Broken)
	}
	// A second run finds nothing expired (the anchors are new).
	if n, err := s.TrimAuditEvents(context.Background(), time.Now().Add(-180*24*time.Hour)); err != nil || n != 0 {
		t.Fatalf("second trim deleted %d err %v", n, err)
	}
}

// After a trim, deleting or changing the anchor the remaining chain starts
// from, or deleting the first row after it, is found.
func TestAuditTrimTamperingIsFound(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tamper func(t *testing.T, s *Store, anchor, first AuditEvent)
	}{
		{"anchor deleted", func(t *testing.T, s *Store, anchor, _ AuditEvent) {
			if err := s.DB().Exec(`DELETE FROM audit_events WHERE id = ?`, anchor.ID).Error; err != nil {
				t.Fatal(err)
			}
		}},
		{"anchor hash changed", func(t *testing.T, s *Store, anchor, _ AuditEvent) {
			if err := s.DB().Exec(`UPDATE audit_events SET anchor_hash = ? WHERE id = ?`, bytes.Repeat([]byte{7}, 32), anchor.ID).Error; err != nil {
				t.Fatal(err)
			}
		}},
		{"first row after the anchor deleted", func(t *testing.T, s *Store, _, first AuditEvent) {
			if err := s.DB().Exec(`DELETE FROM audit_events WHERE id = ?`, first.ID).Error; err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			appendAuditAt(t, s, time.Now().Add(-400*24*time.Hour), 5)
			appendAuditAt(t, s, time.Now().Add(-time.Hour), 3)
			if _, err := s.TrimAuditEvents(context.Background(), time.Now().Add(-180*24*time.Hour)); err != nil {
				t.Fatal(err)
			}
			rows := storedAudit(t, s)
			if rows[0].ID != 6 {
				t.Fatalf("the oldest remaining row is %d, want 6", rows[0].ID)
			}
			var anchor AuditEvent
			for _, r := range rows {
				if r.Action == auditTrimAction {
					anchor = r
				}
			}
			tc.tamper(t, s, anchor, rows[0])
			if got := verifyAll(t, s); got.Broken == nil {
				t.Fatalf("verify after %s = %+v, want broken", tc.name, got)
			}
		})
	}
}

// The trim stops at the first row not yet expired: a row the clock dated
// back, after a newer one, waits for the rows before it.
func TestAuditTrimStopsAtTheFirstUnexpiredRow(t *testing.T) {
	s := newTestStore(t)
	appendAuditAt(t, s, time.Now().Add(-400*24*time.Hour), 2)
	appendAuditAt(t, s, time.Now().Add(-time.Hour), 1)
	appendAuditAt(t, s, time.Now().Add(-500*24*time.Hour), 1)
	appendAuditAt(t, s, time.Now(), 1)
	deleted, err := s.TrimAuditEvents(context.Background(), time.Now().Add(-180*24*time.Hour))
	if err != nil || deleted != 2 {
		t.Fatalf("deleted %d err %v, want the 2 rows before the unexpired one", deleted, err)
	}
	rows := storedAudit(t, s)
	if rows[0].ID != 3 {
		t.Fatalf("oldest remaining %d, want 3", rows[0].ID)
	}
}

// The chain head is never deleted, even expired, so the next append goes on
// from its id; the trim ends with the context.
func TestAuditTrimKeepsTheHeadAndStopsWithItsContext(t *testing.T) {
	s := newTestStore(t)
	appendAuditAt(t, s, time.Now().Add(-400*24*time.Hour), 3)
	deleted, err := s.TrimAuditEvents(context.Background(), time.Now())
	if err != nil || deleted != 2 {
		t.Fatalf("deleted %d err %v, want all but the head", deleted, err)
	}
	if v := verifyAll(t, s); v.Broken != nil {
		t.Fatalf("verify %+v", v)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	appendAuditAt(t, s, time.Now().Add(-400*24*time.Hour), 3)
	if n, err := s.TrimAuditEvents(ctx, time.Now()); err == nil || n != 0 {
		t.Fatalf("a cancelled trim deleted %d (err %v)", n, err)
	}
}

// The status reads the rows and an estimate of their size without walking
// the table, and the trim's reads use the primary key.
func TestAuditEventStatsAndTrimQueryPlans(t *testing.T) {
	s := newTestStore(t)
	if st, err := s.AuditEventStats(context.Background()); err != nil || st.Rows != 0 || st.EstimatedBytes != 0 {
		t.Fatalf("empty stats %+v %v", st, err)
	}
	appendAuditAt(t, s, time.Now().Add(-time.Hour), 5)
	st, err := s.AuditEventStats(context.Background())
	if err != nil || st.Rows != 5 || st.EstimatedBytes < 5*100 || st.OldestAt.IsZero() {
		t.Fatalf("stats %+v %v", st, err)
	}
	for _, q := range []string{
		`SELECT id, at, hash FROM audit_events ORDER BY id ASC LIMIT 200`,
		`SELECT id, at FROM audit_events ORDER BY id DESC LIMIT 1`,
		`DELETE FROM audit_events WHERE id >= 1 AND id <= 200`,
		`SELECT ` + strings.TrimSuffix(auditRowSizeExpr, " AS size") + ` FROM audit_events ORDER BY id DESC LIMIT 200`,
	} {
		plan := queryPlan(t, s.DB(), q, nil)
		if strings.Contains(plan, "TEMP B-TREE") || (strings.Contains(q, "WHERE") && !strings.Contains(plan, "INTEGER PRIMARY KEY")) {
			t.Errorf("plan of %s: %s", q, plan)
		}
	}
}
