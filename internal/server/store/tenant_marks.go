package store

import "gorm.io/gorm"

// Keys the handles set on their statements for the dynamic check of ADR 0094
// decision 5 (tenant_guard.go, compiled in with the tenantguard build tag).
// A mark costs a new statement instance (GORM's getInstance), an entry in its
// settings map and a Session copy each time a handle hands out its *gorm.DB;
// without the tag nothing reads the entry. These are allocations on the
// account paths only, which are not hot paths in the sense of CLAUDE.md.
const (
	tenantGuardTenant = "tenant_guard:tenant"
	tenantGuardAcross = "tenant_guard:across"
)

// markTenant marks db's statements as the tenant handle's for t.
func markTenant(db *gorm.DB, t TenantID) *gorm.DB {
	return db.Set(tenantGuardTenant, t).Session(&gorm.Session{})
}

// markAcrossTenants marks db's statements as the cross-tenant handle's.
func markAcrossTenants(db *gorm.DB) *gorm.DB {
	return db.Set(tenantGuardAcross, true).Session(&gorm.Session{})
}
