package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// A tenant's handle reads only the tenant's events, page by page, newest
// first; its cursor works only in that scope. The cross-tenant view reads
// every tenant, and refuses an action or object filter without a tenant.
func TestAuditReadsAreScopedAndPaged(t *testing.T) {
	s := newTestStore(t)
	appendTestAudit(t, s, 7) // tenants 1,2,1,2,1,2,1
	ctx := context.Background()
	var got []AuditEvent
	cursor := ""
	for i := 0; ; i++ {
		page, err := s.InTenant(1).AuditEvents(ctx, AuditFilter{}, cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, page.Events...)
		if page.Next == "" {
			break
		}
		if strings.Contains(page.Next, "|") {
			t.Fatalf("cursor %q shows its contents", page.Next)
		}
		cursor = page.Next
		if i > 5 {
			t.Fatal("paging never ended")
		}
	}
	if len(got) != 4 {
		t.Fatalf("tenant 1 read %d events, want 4", len(got))
	}
	for i, ev := range got {
		if ev.TenantID != 1 || (i > 0 && (ev.At > got[i-1].At || (ev.At == got[i-1].At && ev.ID > got[i-1].ID))) {
			t.Fatalf("event %d = %+v", i, ev)
		}
	}
	first, _ := s.InTenant(1).AuditEvents(ctx, AuditFilter{}, "", 1)
	if _, err := s.InTenant(2).AuditEvents(ctx, AuditFilter{}, first.Next, 1); !errors.Is(err, ErrAuditCursorInvalid) {
		t.Fatalf("tenant 1's cursor in tenant 2: %v", err)
	}
	if _, err := s.AuditEventsAcrossTenants(ctx, 0, AuditFilter{}, first.Next, 1); !errors.Is(err, ErrAuditCursorInvalid) {
		t.Fatalf("tenant 1's cursor across tenants: %v", err)
	}
	if _, err := s.InTenant(1).AuditEvents(ctx, AuditFilter{}, "not-a-cursor", 1); !errors.Is(err, ErrAuditCursorInvalid) {
		t.Fatalf("a made-up cursor: %v", err)
	}
	all, err := s.AuditEventsAcrossTenants(ctx, 0, AuditFilter{}, "", 0)
	if err != nil || len(all.Events) != 7 {
		t.Fatalf("across tenants %d %v", len(all.Events), err)
	}
	if _, err := s.AuditEventsAcrossTenants(ctx, 0, AuditFilter{Action: "nodes.update"}, "", 0); !errors.Is(err, ErrAuditFilterNeedsTenant) {
		t.Fatalf("action across tenants: %v", err)
	}
	two, err := s.AuditEventsAcrossTenants(ctx, 2, AuditFilter{Action: "nodes.update", ObjectKind: "node", ObjectID: "1"}, "", 0)
	if err != nil || len(two.Events) != 1 || two.Events[0].TenantID != 2 {
		t.Fatalf("tenant 2 by object: %+v %v", two.Events, err)
	}
	window, err := s.InTenant(1).AuditEvents(ctx, AuditFilter{FromMS: 1_002, ToMS: 1_005}, "", 0)
	if err != nil || len(window.Events) != 2 {
		t.Fatalf("time window %+v %v", window.Events, err)
	}
	if page, err := s.InTenant(1).AuditEvents(ctx, AuditFilter{}, "", 999); err != nil || len(page.Events) != 4 {
		t.Fatalf("a limit over the most is capped: %d %v", len(page.Events), err)
	}
}

// The export of the chain is the run of consecutive ids between the two
// boundaries in (at, id) order; a clock that went back leaves a row with an
// earlier at inside the run, and two consecutive exports meet.
func TestAuditExportRangeIsAContiguousRun(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	for _, at := range []int64{1000, 2000, 1500, 3000, 4000} {
		row := &AuditEvent{TenantID: 1, At: at, ActorKind: AuditActorSystem, ActorName: AuditSourceSeed, Action: "nodes.update", Result: AuditResultOK}
		if err := s.db.Transaction(func(tx *gorm.DB) error { return appendAuditEvent(tx, s, row) }); err != nil {
			t.Fatal(err)
		}
	}
	ms := func(v int64) time.Time { return time.UnixMilli(v) }
	export := func(from, to time.Time) []uint64 {
		t.Helper()
		var ids []uint64
		if err := s.ExportAuditChainAcrossTenants(ctx, from, to, func(rows []AuditEvent) error {
			for _, r := range rows {
				ids = append(ids, r.ID)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if got := export(ms(1000), ms(3000)); fmt.Sprint(got) != "[1 2 3]" {
		t.Fatalf("[1000, 3000) = %v, want 1..3 (row 3 dated 1500 inside)", got)
	}
	if got := export(ms(3000), time.Time{}); fmt.Sprint(got) != "[4 5]" {
		t.Fatalf("the next range = %v, want it to start where the first ended", got)
	}
	if got := export(ms(5000), time.Time{}); len(got) != 0 {
		t.Fatalf("a range after the head = %v", got)
	}
	if got := export(ms(3000), ms(1000)); len(got) != 0 {
		t.Fatalf("an empty range = %v", got)
	}
	tenant := 0
	if err := s.InTenant(1).ExportAuditEvents(ctx, 1500, 0, func(rows []AuditEvent) error { tenant += len(rows); return nil }); err != nil || tenant != 4 {
		t.Fatalf("tenant export from 1500 = %d rows, %v", tenant, err)
	}
}

// A verification and an export that run while the trim deletes the old end
// of the chain read page by page without holding the writer: the
// verification starts again from the trim's anchor instead of reporting a
// break, and the export ends early instead of leaving a gap.
func TestAuditVerifyAndExportBesideATrim(t *testing.T) {
	old := auditTrimBatch
	auditTrimBatch = 5
	t.Cleanup(func() { auditTrimBatch = old })
	s := newTestStoreOnDisk(t)
	appendAuditAt(t, s, time.Now().Add(-400*24*time.Hour), 600)
	appendAuditAt(t, s, time.Now().Add(-time.Hour), 5)
	ctx := context.Background()
	done := make(chan error, 1)
	go func() {
		_, err := s.TrimAuditEvents(ctx, time.Now().Add(-180*24*time.Hour))
		done <- err
	}()
	for trimming := true; trimming; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			trimming = false
		default:
		}
		got, err := s.VerifyAuditChain(ctx, nil, 0)
		if err != nil || got.Broken != nil || !got.Done {
			t.Fatalf("verification beside the trim: %+v %v", got, err)
		}
		var last uint64
		err = s.ExportAuditChainAcrossTenants(ctx, time.Time{}, time.Time{}, func(rows []AuditEvent) error {
			for _, r := range rows {
				if last != 0 && r.ID != last+1 {
					return fmt.Errorf("gap after %d: %d", last, r.ID)
				}
				last = r.ID
			}
			return nil
		})
		// The trim may cut the run ahead of the export: it then ends,
		// never with a gap.
		if err != nil && !errors.Is(err, ErrAuditExportCut) {
			t.Fatalf("export beside the trim: %v", err)
		}
	}
}

// Every list and export query is served by its index, with no sort and no
// scan of the table (ADR 0104 decision 8).
func TestAuditReadQueryPlans(t *testing.T) {
	s := newTestStore(t)
	appendTestAudit(t, s, 3)
	for _, tc := range []struct {
		name, query string
		args        []any
		want        string
	}{
		{"tenant list", `SELECT * FROM audit_events WHERE tenant_id = ? ORDER BY at DESC, id DESC LIMIT 51`, []any{1}, "idx_audit_events_tenant_at"},
		{"tenant list after a cursor", `SELECT * FROM audit_events WHERE tenant_id = ? AND (at < ? OR (at = ? AND id < ?)) ORDER BY at DESC, id DESC LIMIT 51`, []any{1, 5, 5, 9}, "idx_audit_events_tenant_at"},
		{"tenant time range", `SELECT * FROM audit_events WHERE tenant_id = ? AND at >= ? AND at < ? ORDER BY at DESC, id DESC LIMIT 51`, []any{1, 1, 9}, "idx_audit_events_tenant_at"},
		{"tenant by action", `SELECT * FROM audit_events WHERE tenant_id = ? AND action = ? ORDER BY at DESC, id DESC LIMIT 51`, []any{1, "nodes.update"}, "idx_audit_events_tenant_action_at"},
		{"tenant by object", `SELECT * FROM audit_events WHERE tenant_id = ? AND object_kind = ? AND object_id = ? ORDER BY at DESC, id DESC LIMIT 51`, []any{1, "node", "1"}, "idx_audit_events_tenant_object_at"},
		{"across tenants", `SELECT * FROM audit_events ORDER BY at DESC, id DESC LIMIT 51`, nil, "idx_audit_events_at"},
		{"by actor", `SELECT * FROM audit_events WHERE actor_user_id = ? ORDER BY at DESC, id DESC LIMIT 51`, []any{7}, "idx_audit_events_actor_at"},
		{"by client", `SELECT * FROM audit_events WHERE client_addr = ? ORDER BY at DESC, id DESC LIMIT 51`, []any{"203.0.113.9"}, "idx_audit_events_client_at"},
		{"by credential", `SELECT * FROM audit_events WHERE credential_ref = ? ORDER BY at DESC, id DESC LIMIT 51`, []any{"s:0"}, "idx_audit_events_credential_at"},
		{"export boundary", `SELECT id FROM audit_events WHERE at >= ? ORDER BY at ASC, id ASC LIMIT 1`, []any{5}, "idx_audit_events_at"},
		{"export page", `SELECT * FROM audit_events WHERE id > ? AND id <= ? ORDER BY id ASC LIMIT 500`, []any{0, 9}, "INTEGER PRIMARY KEY"},
		{"tenant export page", `SELECT * FROM audit_events WHERE tenant_id = ? AND at >= ? AND (at > ? OR (at = ? AND id > ?)) ORDER BY at ASC, id ASC LIMIT 500`, []any{1, 0, 3, 3, 4}, "idx_audit_events_tenant_at"},
	} {
		plan := queryPlan(t, s.DB(), tc.query, tc.args)
		t.Logf("%s: %s", tc.name, plan)
		if !strings.Contains(plan, tc.want) || strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "SCAN audit_events ") && !strings.Contains(plan, "USING") {
			t.Errorf("%s: plan %q, want %q and no sort or scan", tc.name, plan, tc.want)
		}
	}
}

// A committed append announces its tenant on the bus, after the commit; a
// rolled back one announces nothing.
func TestAuditEventTopicAnnouncesCommittedTenants(t *testing.T) {
	s := newTestStore(t)
	sub := s.Bus.Subscribe(16)
	defer sub.Close()
	ensureTestTenant(t, s, 2)
	u := &User{TenantID: 2, Username: "dave", Role: "user"}
	if err := s.DB().Create(u).Error; err != nil {
		t.Fatal(err)
	}
	a := testAudit
	a.Mark = NewAuditMark()
	if _, err := s.InTenant(2).LockUser(a, u.ID, "nope", nil); err == nil {
		t.Fatal("bad lock accepted")
	}
	if _, err := s.InTenant(2).DisableUser(a, u.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-sub.C():
			c, ok := AuditEventChangeOf(ev)
			if !ok {
				continue
			}
			if c.Tenant != 2 {
				t.Fatalf("announced tenant %d", c.Tenant)
			}
			return
		case <-deadline:
			t.Fatal("no audit_event announced")
		}
	}
}

// AuditEventChangeOf reads only its topic and reason, and a tenant id.
func TestAuditEventChangeOf(t *testing.T) {
	for _, tc := range []struct {
		ev bus.Event
		ok bool
	}{
		{bus.Event{Topic: AuditEventTopic, Key: "3", Reason: AuditEventsAppended}, true},
		{bus.Event{Topic: AuditEventTopic, Key: "0", Reason: AuditEventsAppended}, false},
		{bus.Event{Topic: AuditEventTopic, Key: "x", Reason: AuditEventsAppended}, false},
		{bus.Event{Topic: AuditEventTopic, Key: "3", Reason: "other"}, false},
		{bus.Event{Topic: NodeFleetTopic, Key: "3", Reason: AuditEventsAppended}, false},
	} {
		if c, ok := AuditEventChangeOf(tc.ev); ok != tc.ok || (ok && c.Tenant != 3) {
			t.Errorf("%+v = %+v %v", tc.ev, c, ok)
		}
	}
}

// newTestStoreOnDisk is a store on a database file, with the read pool a
// file database has (an in-memory one reads on the writer).
func newTestStoreOnDisk(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// Rows missing in the middle that no trim explains are a break, not a
// restart: the verification reports the first row after the hole.
func TestAuditVerifyReportsAHoleNoTrimExplains(t *testing.T) {
	s := newTestStore(t)
	appendTestAudit(t, s, 6)
	if err := s.DB().Exec(`DELETE FROM audit_events WHERE id IN (3, 4)`).Error; err != nil {
		t.Fatal(err)
	}
	if got := verifyAll(t, s); got.BrokenID != 5 {
		t.Fatalf("verify = %+v, want broken at 5", got)
	}
}

// The tenant's export holds its rows in (at, id) order, page by page.
func TestTenantAuditExportIsTheTenantsRows(t *testing.T) {
	s := newTestStore(t)
	appendTestAudit(t, s, 7)
	var got []AuditEvent
	if err := s.InTenant(2).ExportAuditEvents(context.Background(), 0, 0, func(rows []AuditEvent) error { got = append(got, rows...); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("tenant 2 exported %d rows, want 3", len(got))
	}
	for _, r := range got {
		if r.TenantID != 2 {
			t.Fatalf("row of tenant %d", r.TenantID)
		}
	}
}
