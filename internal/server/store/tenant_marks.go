//go:build tenantguard

package store

import "gorm.io/gorm"

// Keys the handles set on their statements for the dynamic check of ADR 0094
// decision 5 (tenant_guard.go). The marks are compiled in only with the
// tenantguard build tag: a mark costs a new statement instance (GORM's
// getInstance), an entry in its settings map and a Session copy each time a
// handle hands out its *gorm.DB, and the handles run on per-event and
// per-report paths once the resource tables move onto them (ADR 0099
// decision 2). Without the tag the marks are the identity
// (tenant_guard_off.go) and production statements pay nothing for them.
const (
	tenantGuardTenant  = "tenant_guard:tenant"
	tenantGuardAcross  = "tenant_guard:across"
	tenantGuardParents = "tenant_guard:parents"
)

// markTenant marks db's statements as the tenant handle's for t.
func markTenant(db *gorm.DB, t TenantID) *gorm.DB {
	return db.Set(tenantGuardTenant, t).Session(&gorm.Session{})
}

// markAcrossTenants marks db's statements as the cross-tenant handle's.
func markAcrossTenants(db *gorm.DB) *gorm.DB {
	return db.Set(tenantGuardAcross, true).Session(&gorm.Session{})
}

// parentBinding is the parent rows a handle method read before raw SQL on a
// tenant child table: the child, its foreign key column and the ids.
type parentBinding struct {
	table, column string
	ids           []uint
}

// markParentIDs records, on a handle's db, the parent ids that raw SQL on the
// child table filters by (ADR 0099 decision 2): the check reads those
// parents and refuses the statement when one is not the handle's tenant's.
// Only raw SQL needs it; a GORM statement shows its parent predicate in its
// WHERE. Bindings for several children add up.
func markParentIDs(db *gorm.DB, table, column string, ids ...uint) *gorm.DB {
	var bound []parentBinding
	if v, ok := db.Get(tenantGuardParents); ok {
		bound, _ = v.([]parentBinding)
	}
	bound = append(bound[:len(bound):len(bound)], parentBinding{table: table, column: column, ids: append([]uint(nil), ids...)})
	return db.Set(tenantGuardParents, bound).Session(&gorm.Session{})
}
