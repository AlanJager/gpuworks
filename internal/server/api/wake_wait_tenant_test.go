package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestWakeYieldNamesOnlyTheWakingTenants' ./internal/server/api/

// newTenantWakeWaitFixture is newWakeWaitFixture with the co-tenant holding
// the card in tenant 2: cards are shared by every tenant.
func newTenantWakeWaitFixture(t *testing.T, coTenantSleepable bool) wakeWaitFixture {
	t.Helper()
	f := newSleepFixture(t)
	// The default tenant's deployment first: the fixture owns it by account
	// 1, which must not be the second tenant's account.
	sleeper := f.deployment(t, &store.Deployment{Name: "sleeper", ServedName: "sleeper", Engine: "vllm", Sleepable: true, DesiredSleep: 1})
	f.instance(t, sleeper, "sleeper-1", 1)
	if err := f.st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	carol, _, err := f.st.InTenant(2).CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	newcomer := f.deployment(t, &store.Deployment{TenantID: 2, OwnerAccountID: carol.ID, Name: "their-secret", ServedName: "their-secret", Engine: "vllm", Sleepable: coTenantSleepable})
	f.instance(t, newcomer, "newcomer-1", 0)
	return wakeWaitFixture{sleepFixture: f, sleeper: sleeper, newcomer: newcomer}
}

// A yielding wake names only the occupants of the waking deployment's
// tenant (ADR 0099 decision 7): an occupant of another tenant that cannot
// sleep is counted in WAKE_YIELD_BLOCKED's other_tenants, and one put to
// sleep in yielded_other_tenants; its name appears in neither answer nor in
// the waking deployment's event.
func TestWakeYieldNamesOnlyTheWakingTenantsOccupants(t *testing.T) {
	t.Run("blocked", func(t *testing.T) {
		f := newTenantWakeWaitFixture(t, false)
		status, body := f.deploymentCall(t, f.sleeper.ID, "?yield=true")
		code, params := errorBody(t, body)
		if status != http.StatusConflict || code != "WAKE_YIELD_BLOCKED" || strings.Contains(body, "their-secret") {
			t.Fatalf("yield = %d %s, want 409 WAKE_YIELD_BLOCKED without the other tenant's name", status, body)
		}
		if got, _ := json.Marshal(params["occupants"]); string(got) != `[]` {
			t.Fatalf("occupants = %s, want []", got)
		}
		if got, _ := json.Marshal(params["other_tenants"]); string(got) != `1` {
			t.Fatalf("other_tenants = %s, want 1", got)
		}
	})
	t.Run("yielded", func(t *testing.T) {
		f := newTenantWakeWaitFixture(t, true)
		status, body := f.deploymentCall(t, f.sleeper.ID, "?yield=true")
		const want = `{"status":"waiting","woken":[],"waiting":["sleeper-1"],"yielded":[],"yielded_held":[],"yielded_other_tenants":1}`
		if status != http.StatusAccepted || body != want {
			t.Fatalf("wake?yield=true = %d %s, want 202 %s", status, body, want)
		}
		if got := sleepIntent(t, f.st, "newcomer-1"); got != 1 {
			t.Fatalf("the other tenant's occupant was not put to sleep (desired_sleep %d)", got)
		}
		events, err := f.st.DeploymentEvents(f.sleeper.ID, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range events {
			if strings.Contains(ev.Data, "their-secret") {
				t.Fatalf("the waking deployment's event names the other tenant's occupant: %s %s", ev.Code, ev.Data)
			}
		}
	})
}
