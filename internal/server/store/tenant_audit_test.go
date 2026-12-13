package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// Creating a tenant records, in its transaction, the tenant's event in the
// default tenant (its id and slug) and, when it creates the first
// administrator, the account's event in the new tenant; a refused creation
// records nothing. A rename records one event on the tenant, and a rename to
// the name it has records none and marks the request unchanged.
//
//	go test -tags tenantguard ./internal/server/store -run '^TestTenantWritesRecordTheirEvents$'
func TestTenantWritesRecordTheirEvents(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a := testAudit
	a.Action, a.Mark = "tenants.manage", NewAuditMark()
	created, err := s.CreateTenant(ctx, a, NewTenant{Slug: "east", Name: "East", Admin: &NewTenantAdmin{Username: "ops"}}, noLimit)
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprint(created.Tenant.ID)
	rows := storedAudit(t, s)
	if len(rows) != 2 || a.Mark.Committed() != 2 {
		t.Fatalf("%d events, %d committed, want 2", len(rows), a.Mark.Committed())
	}
	want := [][4]string{
		{fmt.Sprint(DefaultTenantID), AuditObjectTenant, id, "east"},
		{id, AuditObjectUser, fmt.Sprint(created.Admin.ID), "ops"},
	}
	for i, row := range rows {
		got := [4]string{fmt.Sprint(row.TenantID), deref(row.ObjectKind), deref(row.ObjectID), deref(row.ObjectName)}
		if got != want[i] || row.Action != "tenants.manage" || row.Result != AuditResultOK {
			t.Fatalf("event %d = %v %s %s, want %v tenants.manage ok", i, got, row.Action, row.Result, want[i])
		}
	}

	for _, n := range []NewTenant{{Slug: "east", Name: "Again"}, {Slug: "-bad", Name: "Bad"}} {
		if _, err := s.CreateTenant(ctx, a, n, noLimit); err == nil {
			t.Fatalf("creating %q succeeded", n.Slug)
		}
	}
	if _, err := s.CreateTenant(ctx, a, NewTenant{Slug: "west", Name: "West"}, limitOf(2)); !errors.Is(err, ErrTenantCapacityReached) {
		t.Fatalf("past the capacity: %v", err)
	}
	if n := len(storedAudit(t, s)); n != 2 {
		t.Fatalf("refused creations left %d events, want 2", n)
	}

	rename := testAudit
	rename.Action, rename.Mark = "tenants.manage", NewAuditMark()
	if _, err := s.RenameTenant(ctx, rename, created.Tenant.ID, "East branch"); err != nil {
		t.Fatal(err)
	}
	rows = storedAudit(t, s)
	if len(rows) != 3 || deref(rows[2].ObjectKind) != AuditObjectTenant || deref(rows[2].ObjectID) != id || deref(rows[2].ObjectName) != "east" || rows[2].TenantID != DefaultTenantID {
		t.Fatalf("after the rename: %d events, last %+v", len(rows), rows[len(rows)-1])
	}
	same := testAudit
	same.Mark = NewAuditMark()
	if _, err := s.RenameTenant(ctx, same, created.Tenant.ID, "East branch"); err != nil {
		t.Fatal(err)
	}
	if n := len(storedAudit(t, s)); n != 3 || !same.Mark.Unchanged() {
		t.Fatalf("a rename to the same name left %d events (want 3), unchanged %v", n, same.Mark.Unchanged())
	}
	if v := verifyAll(t, s); v.Broken != nil || v.Checked != 3 {
		t.Fatalf("verify = %+v", v)
	}
}
