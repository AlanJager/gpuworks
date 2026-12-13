package store

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// auditRowsAcross is n rows dealt in turn to tenants 1..tenants, as a set
// of objects of several tenants records them.
func auditRowsAcross(n, tenants int) []*AuditEvent {
	rows := make([]*AuditEvent, n)
	for i := range rows {
		rows[i] = &AuditEvent{TenantID: TenantID(i%tenants + 1), At: int64(100 + i), ActorKind: AuditActorSession, ActorName: "alice", Action: "nodes.delete", Result: AuditResultOK}
	}
	return rows
}

// countStatements counts the statements s runs from now until the test
// ends; reset sets the count to zero and answers what it was.
func countStatements(t *testing.T, s *Store) (reset func() int64) {
	t.Helper()
	var n atomic.Int64
	count := func(*gorm.DB) { n.Add(1) }
	cb := s.DB().Callback()
	const hook = "test:count_audit_statements"
	for _, register := range []func() error{
		func() error { return cb.Query().After("gorm:query").Register(hook, count) },
		func() error { return cb.Create().After("gorm:create").Register(hook, count) },
		func() error { return cb.Update().After("gorm:update").Register(hook, count) },
		func() error { return cb.Delete().After("gorm:delete").Register(hook, count) },
		func() error { return cb.Row().After("gorm:row").Register(hook, count) },
		func() error { return cb.Raw().After("gorm:raw").Register(hook, count) },
	} {
		if err := register(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = cb.Query().Remove(hook)
		_ = cb.Create().Remove(hook)
		_ = cb.Update().Remove(hook)
		_ = cb.Delete().Remove(hook)
		_ = cb.Row().Remove(hook)
		_ = cb.Raw().Remove(hook)
	})
	return func() int64 { return n.Swap(0) }
}

// One append of rows of several tenants reads the chain's one head once and
// inserts once per tenant present for each auditInsertBatch (50) of that
// tenant's rows: 1 + T statements for up to 50 rows a tenant, and one more
// insert for each further 50 of one tenant (1 + 21 for 1001 rows of one
// tenant). Each row is stored in its own tenant, in the order given, and the
// chain verifies.
//
//	go test -tags tenantguard ./internal/server/store -run TestAuditAppendAcrossTenantsReadsTheHeadOnceAndInsertsOncePerTenant
func TestAuditAppendAcrossTenantsReadsTheHeadOnceAndInsertsOncePerTenant(t *testing.T) {
	s := newTestStore(t)
	for id := TenantID(2); id <= 20; id++ {
		ensureTestTenant(t, s, id)
	}
	appendTestAudit(t, s, 1)
	statements := countStatements(t, s)
	stored := 1
	for _, c := range []struct{ rows, tenants, inserts int }{
		{1, 1, 1}, {50, 1, 1}, {2, 2, 2}, {100, 2, 2}, {20, 20, 20}, {200, 20, 20},
		{51, 1, 2}, {200, 1, 4}, {200, 2, 4}, {500, 1, 10}, {501, 1, 11}, {1001, 1, 21}, {1002, 2, 22}, {103, 2, 4},
	} {
		rows := auditRowsAcross(c.rows, c.tenants)
		statements()
		if err := s.db.Transaction(func(tx *gorm.DB) error { return appendAuditEvents(tx, s, rows) }); err != nil {
			t.Fatal(err)
		}
		if got, want := statements(), int64(1+c.inserts); got != want {
			t.Fatalf("%d rows of %d tenants: %d statements, want %d (one head read, one insert per tenant per %d rows)", c.rows, c.tenants, got, want, auditInsertBatch)
		}
		all := storedAudit(t, s)
		if len(all) != stored+c.rows {
			t.Fatalf("%d rows of %d tenants: %d rows stored, want %d", c.rows, c.tenants, len(all), stored+c.rows)
		}
		for i, row := range all[stored:] {
			if row.TenantID != rows[i].TenantID || row.At != rows[i].At {
				t.Fatalf("%d rows of %d tenants: row %d is tenant %d at %d, want tenant %d at %d", c.rows, c.tenants, i, row.TenantID, row.At, rows[i].TenantID, rows[i].At)
			}
		}
		stored = len(all)
	}
	if got := verifyAll(t, s); got.Broken != nil || got.Checked != int64(stored) {
		t.Fatalf("verify = %+v, want %d rows checked", got, stored)
	}
}

// An append of 200 rows of 20 tenants (a batch write of 200 objects spread
// over tenants) and one of 400 rows of one tenant (a cascade below the
// documented bound) each hold the writer under the 100 ms target of a batch
// write (docs/dev/batch-operations.md). One of 1000 rows of one tenant (a
// Slurm entry deleted with 1000 nodes) is over that target: ADR 0104
// 实施状态 records that a cascade of more than about 500 events in one
// tenant holds the writer past 100 ms (about 160 ms at 1000) until large
// cascades get chunked transactions with the deletion design, and the case
// holds it under 250 ms, room for the tenant check's build tag and a loaded
// host. This is the append alone; the deletion it goes with is measured on
// its own.
//
//	GPUWORKS_TEST_PERF=1 go test -tags tenantguard -count=1 -v -run '^TestAuditAppendAcrossTwentyTenantsHoldsTheWriterBriefly$' ./internal/server/store/
func TestAuditAppendAcrossTwentyTenantsHoldsTheWriterBriefly(t *testing.T) {
	if os.Getenv("GPUWORKS_TEST_PERF") != "1" {
		t.Skip("write-lock hold on a database file; set GPUWORKS_TEST_PERF=1 on an idle host to run (full command in the test's doc comment)")
	}
	const rounds = 3
	s, err := Open(filepath.Join(t.TempDir(), "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for id := TenantID(2); id <= 20; id++ {
		ensureTestTenant(t, s, id)
	}
	appendTestAudit(t, s, 1000)
	for _, c := range []struct {
		rows, tenants int
		target        time.Duration
	}{{200, 20, 100 * time.Millisecond}, {400, 1, 100 * time.Millisecond}, {1000, 1, 250 * time.Millisecond}} {
		for r := range rounds {
			batch := auditRowsAcross(c.rows, c.tenants)
			began := time.Now()
			if err := s.db.Transaction(func(tx *gorm.DB) error { return appendAuditEvents(tx, s, batch) }); err != nil {
				t.Fatal(err)
			}
			held := time.Since(began)
			t.Logf("round %d: %d rows of %d tenants held the writer %v (target %v); race=%v", r+1, c.rows, c.tenants, held, c.target, raceDetectorEnabled)
			if !raceDetectorEnabled && held > c.target {
				t.Errorf("round %d: %d rows of %d tenants: %v, over the %v target", r+1, c.rows, c.tenants, held, c.target)
			}
		}
	}
	if got := verifyAll(t, s); got.Broken != nil {
		t.Fatalf("verify = %+v", got)
	}
}

// Appends from many writers at once, of several tenants, never fork the
// chain: the head is read and the rows inserted in the writer transaction,
// which the store's one writer serialises, so every row links to the one
// before it and the whole chain verifies (ADR 0104 decision 9).
//
//	go test -tags tenantguard ./internal/server/store -run TestConcurrentAuditAppendsKeepOneChain
func TestConcurrentAuditAppendsKeepOneChain(t *testing.T) {
	s := newTestStore(t)
	ensureTestTenant(t, s, 2)
	ensureTestTenant(t, s, 3)
	const writers, appends = 8, 25
	errs := make(chan error, writers)
	for w := range writers {
		go func() {
			for i := range appends {
				rows := auditRowsAcross(1+(w+i)%3, 3)
				if err := s.db.Transaction(func(tx *gorm.DB) error { return appendAuditEvents(tx, s, rows) }); err != nil {
					errs <- err
					return
				}
			}
			errs <- nil
		}()
	}
	for range writers {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	stored := storedAudit(t, s)
	for i, row := range stored {
		if row.ID != uint64(i+1) {
			t.Fatalf("row %d has id %d: the chain has a gap or a fork", i, row.ID)
		}
	}
	if got := verifyAll(t, s); got.Broken != nil || got.Checked != int64(len(stored)) {
		t.Fatalf("verify = %+v over %d rows", got, len(stored))
	}
}
