package api

import (
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// A throttled sign-in is recorded against the account of the tenant the
// sign-in names (ADR 0104 decision 4): a tenant's account throttled through
// its tenant's slug gets its LOGIN_THROTTLED event in that tenant, and the
// default tenant's account of the same name gets none; a slug no tenant has
// records nothing, even for a name the default tenant has.
//
//	go test -tags tenantguard ./internal/server/api -run TestAThrottledSignInIsRecordedInItsTenant
func TestAThrottledSignInIsRecordedInItsTenant(t *testing.T) {
	rig := newAuditRig(t)
	if err := rig.st.DB().Exec(`INSERT INTO tenants (id, slug, name, created_at) VALUES (2, 'acme', 'Acme', CURRENT_TIMESTAMP)`).Error; err != nil {
		t.Fatal(err)
	}
	carol := &store.User{TenantID: 2, Username: "admin", Role: "user", PasswordHash: mustHash(t, "carol-password-2026!")}
	if err := rig.st.DB().Create(carol).Error; err != nil {
		t.Fatal(err)
	}
	throttledEvents := func() []store.AuditEvent {
		t.Helper()
		var out []store.AuditEvent
		for _, ev := range rig.flushed() {
			if deref(ev.Code) == ErrorLoginThrottled {
				out = append(out, ev)
			}
		}
		return out
	}

	before := len(rig.flushed())
	throttled := 0
	for i := 0; i < 10; i++ {
		rec := rig.doFrom("198.51.100.40:999", "", http.MethodPost, "/api/v1/auth/login", `{"tenant":"zzz","username":"admin","password":"wrong-password-1"}`)
		if rec.Code == http.StatusTooManyRequests {
			throttled++
		}
	}
	if throttled == 0 {
		t.Fatal("the unknown slug's sign-ins were never throttled")
	}
	if all := rig.flushed(); len(all) != before {
		t.Fatalf("an unknown slug's sign-ins recorded %+v, want nothing", all[before:])
	}

	throttled = 0
	for i := 0; i < 10; i++ {
		rec := rig.doFrom("198.51.100.41:999", "", http.MethodPost, "/api/v1/auth/login", `{"tenant":"acme","username":"admin","password":"wrong-password-1"}`)
		if rec.Code == http.StatusTooManyRequests {
			throttled++
		}
	}
	got := throttledEvents()
	if throttled == 0 || len(got) != throttled {
		t.Fatalf("%d throttled answers, %d LOGIN_THROTTLED events %+v; want one event per throttled answer", throttled, len(got), got)
	}
	for _, ev := range got {
		if ev.TenantID != 2 || deref(ev.ObjectID) != store.AuditObjectID(carol.ID) || ev.ActorName != "admin" || ev.ActorUserID == nil || *ev.ActorUserID != carol.ID {
			t.Fatalf("throttled event %+v, want the account %d of tenant 2", ev, carol.ID)
		}
	}
}
