package store

import (
	"fmt"
	"strings"
	"testing"
)

// Each of the three display-name writes (an administrator's, the account's
// own, a connector's) appends one event in its writing transaction, naming
// the account and never the value; an unchanged value and a refused write
// append none; an event that cannot be written fails the write, which then
// changes nothing (ADR 0135 decision 5, ADR 0104 decision 2).
//
//	go test -tags tenantguard ./internal/server/store -run TestDisplayNameWritesAppendTheirEvents
func TestDisplayNameWritesAppendTheirEvents(t *testing.T) {
	st := openUserIdentitiesStore(t)
	first := st.InTenant(DefaultTenantID)
	carol, _, err := first.CreateNamedExternalUser(testAudit, "carol", "", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	local := insertUser(t, st, "lucy", "user", false)
	const value = "sentinel-display-4c1d"
	writes := []struct {
		name string
		id   uint
		do   func(v string) error
	}{
		{"administrator", carol.ID, func(v string) error { _, err := first.SetUserDisplayName(testAudit, carol.ID, v); return err }},
		{"own", local.ID, func(v string) error { _, err := first.SetOwnDisplayName(testAudit, local.ID, v); return err }},
		{"connector", carol.ID, func(v string) error {
			_, err := first.SetLinkedAccountDisplayName(testAudit, "acme", "corp:9", v+" by sync")
			return err
		}},
	}
	for _, w := range writes {
		before := len(storedAudit(t, st))
		for range 2 {
			if err := w.do(value); err != nil {
				t.Fatalf("%s: %v", w.name, err)
			}
		}
		all := storedAudit(t, st)
		if len(all) != before+1 {
			t.Fatalf("%s: a write and the same value again appended %d events, want 1", w.name, len(all)-before)
		}
		ev := all[before]
		if deref(ev.ObjectKind) != AuditObjectUser || deref(ev.ObjectID) != fmt.Sprint(w.id) || ev.TenantID != DefaultTenantID || ev.Result != AuditResultOK {
			t.Fatalf("%s: event %+v", w.name, ev)
		}
		if strings.Contains(fmt.Sprintf("%+v %s", ev, deref(ev.ObjectName)), value) {
			t.Fatalf("%s: the event holds the display name", w.name)
		}
	}

	// Refused writes append nothing.
	before := len(storedAudit(t, st))
	if _, err := first.SetUserDisplayName(testAudit, carol.ID, "C\x00"); err == nil {
		t.Fatal("an invalid display name was written")
	}
	if _, err := first.SetOwnDisplayName(testAudit, carol.ID, "Carol"); err == nil {
		t.Fatal("a linked account named itself")
	}
	if n := len(storedAudit(t, st)) - before; n != 0 {
		t.Fatalf("refused writes appended %d events", n)
	}

	// The event's insert fails: the display name stays as it was.
	if err := st.DB().Exec(`CREATE TRIGGER audit_fails BEFORE INSERT ON audit_events BEGIN SELECT RAISE(ABORT, 'injected'); END`).Error; err != nil {
		t.Fatal(err)
	}
	for _, w := range writes {
		if err := w.do("Changed"); err == nil {
			t.Fatalf("%s: a write whose event failed succeeded", w.name)
		}
		if u, err := first.UserByID(w.id); err != nil || strings.HasPrefix(u.DisplayName, "Changed") {
			t.Fatalf("%s: the display name after the failed write: %q %v", w.name, u.DisplayName, err)
		}
	}
}
