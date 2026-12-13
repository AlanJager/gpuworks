package api

import (
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// withTenantCapacity gives the rig a tenant capacity in force with no
// limit, as an extension that grants tenants does.
func withTenantCapacity(_ *testing.T, d *Deps) {
	d.Extensions.TenantCapacity = func() *store.TenantLimit { return nil }
}

// A tenant creation refused because no tenant capacity is in force
// records one refused event with TENANT_CAPACITY_NOT_SET and no ok event,
// and creates nothing (ADR 0104 decision 3, ADR 0136 decision 11.4).
//
//	go test -tags tenantguard ./internal/server/api -run TestATenantCreationWithoutCapacityIsRecordedRefused
func TestATenantCreationWithoutCapacityIsRecordedRefused(t *testing.T) {
	rig := newAuditRig(t)
	before := len(rig.flushed())
	rec := rig.request(http.MethodPost, "/api/v1/tenants", `{"slug":"east","name":"East"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("create = %d %s, want 409", rec.Code, rec.Body)
	}
	all := rig.flushed()
	if len(all) != before+1 {
		t.Fatalf("%d events, want one refused: %+v", len(all)-before, all[before:])
	}
	ev := all[before]
	if ev.Result != store.AuditResultRefused || deref(ev.Code) != messages.ErrorTenantCapacityNotSet || ev.TenantID != store.DefaultTenantID {
		t.Fatalf("event %+v code %q, want refused %s in the default tenant", ev, deref(ev.Code), messages.ErrorTenantCapacityNotSet)
	}
	var tenants int64
	if err := rig.st.DB().Model(&store.Tenant{}).Count(&tenants).Error; err != nil {
		t.Fatal(err)
	}
	if tenants != 1 {
		t.Fatalf("%d tenants, want only the default", tenants)
	}
}
