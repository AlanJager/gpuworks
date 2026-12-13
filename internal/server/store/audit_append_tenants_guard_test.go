//go:build tenantguard

package store

import (
	"testing"

	"gorm.io/gorm"
)

// An audit row is inserted only through the handle of its own tenant: one
// that names another tenant than the handle's is refused by the tenant
// check, so an append across tenants cannot store a row in a tenant other
// than its object's, and nothing is stored. probeTenantGuard has the check
// answer the refusal as an error instead of ending the process.
//
//	go test -tags tenantguard ./internal/server/store -run TestAuditRowOfAnotherTenantIsRefused
func TestAuditRowOfAnotherTenantIsRefused(t *testing.T) {
	s := newTestStore(t)
	ensureTestTenant(t, s, 2)
	row := &AuditEvent{ID: 1, TenantID: 2, At: 1, ActorKind: AuditActorSession, ActorName: "mallory", Action: "nodes.delete", Result: AuditResultOK, Hash: make([]byte, 32), PrevHash: make([]byte, 32), HashVersion: AuditHashVersion}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		return s.InTenant(DefaultTenantID).mark(probeTenantGuard(tx)).Create(row).Error
	})
	refused(t, "an audit row of tenant 2 through the default tenant's handle", err)
	if n := len(storedAudit(t, s)); n != 0 {
		t.Fatalf("%d rows stored after the refusal", n)
	}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		return acrossTenants(probeTenantGuard(tx)).auditEvents().Create(row).Error
	})
	refused(t, "an audit row through the cross-tenant handle", err)
	if n := len(storedAudit(t, s)); n != 0 {
		t.Fatalf("%d rows stored after the second refusal", n)
	}
}
