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

// parentBinding is what a handle method binds before raw SQL on a tenant
// child table: the child, the one condition its SQL filters the child by
// (`deployment_id = ?` or `deployment_id IN ?`, on a key column, as written
// in the SQL) and the parent ids that condition may take, which the method
// read in its tenant.
type parentBinding struct {
	table, condition string
	ids              []uint
}

// markParentIDs records, on a handle's db, the condition raw SQL on the child
// table filters by and the parent ids it may take (ADR 0099 decision 2). The
// check accepts the SQL only when every read of the child has that
// condition ANDed at the top of its WHERE, with arguments among ids, and
// every id is a parent of the handle's tenant. Only raw SQL needs it; a GORM
// statement shows its parent predicate in its WHERE. Bindings add up.
func markParentIDs(db *gorm.DB, table, condition string, ids ...uint) *gorm.DB {
	var bound []parentBinding
	if v, ok := db.Get(tenantGuardParents); ok {
		bound, _ = v.([]parentBinding)
	}
	bound = append(bound[:len(bound):len(bound)], parentBinding{table: table, condition: condition, ids: append([]uint(nil), ids...)})
	return db.Set(tenantGuardParents, bound).Session(&gorm.Session{})
}
