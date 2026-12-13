package store

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"
)

// A flush appends each run of one tenant's queued events with one read of
// the chain's head and one insert per auditInsertBatch events, so its
// statements grow by the batch, not by the event; runs of different
// tenants keep the order they were queued in, and the chain verifies.
//
//	go test -tags tenantguard ./internal/server/store -run TestAuditQueueFlushAppendsEachTenantsRunAtOnce
func TestAuditQueueFlushAppendsEachTenantsRunAtOnce(t *testing.T) {
	s := newTestStore(t)
	ensureTestTenant(t, s, 2)
	var statements atomic.Int64
	count := func(*gorm.DB) { statements.Add(1) }
	cb := s.DB().Callback()
	const hook = "test:count_flush_statements"
	if err := cb.Query().After("gorm:query").Register(hook, count); err != nil {
		t.Fatal(err)
	}
	if err := cb.Create().After("gorm:create").Register(hook, count); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cb.Query().Remove(hook)
		_ = cb.Create().Remove(hook)
	})
	flush := func(n int, tenant TenantID) int64 {
		for i := range n {
			a := refusal(fmt.Sprintf("actor-%d-%d", tenant, i), "203.0.113.1")
			a.Tenant = tenant
			s.QueueAudit(a, AuditObject{ID: fmt.Sprint(i)}, AuditResultRefused, "ACTION_NOT_ALLOWED")
		}
		statements.Store(0)
		s.FlushAuditQueue(context.Background())
		return statements.Load()
	}
	for _, n := range []int{3, 60} {
		want := int64(1 + (n+auditInsertBatch-1)/auditInsertBatch)
		if got := flush(n, DefaultTenantID); got != want {
			t.Fatalf("a flush of %d events ran %d statements, want %d (one head read, one insert per %d events)", n, got, want, auditInsertBatch)
		}
	}
	for i, tenant := range []TenantID{DefaultTenantID, DefaultTenantID, 2, 2, DefaultTenantID} {
		a := refusal(fmt.Sprintf("order-%d", i), "203.0.113.1")
		a.Tenant = tenant
		s.QueueAudit(a, AuditObject{ID: fmt.Sprintf("o%d", i)}, AuditResultRefused, "ACTION_NOT_ALLOWED")
	}
	s.FlushAuditQueue(context.Background())
	rows := storedAudit(t, s)
	if len(rows) != 68 {
		t.Fatalf("%d rows, want 68", len(rows))
	}
	for i, want := range []TenantID{DefaultTenantID, DefaultTenantID, 2, 2, DefaultTenantID} {
		row := rows[63+i]
		if deref(row.ObjectID) != fmt.Sprintf("o%d", i) || row.TenantID != want {
			t.Fatalf("row %d = object %q tenant %d, want o%d in tenant %d", 63+i, deref(row.ObjectID), row.TenantID, i, want)
		}
	}
	if v := verifyAll(t, s); v.Broken != nil || v.Checked != 68 {
		t.Fatalf("verify = %+v", v)
	}
}
