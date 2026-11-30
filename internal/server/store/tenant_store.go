package store

import "gorm.io/gorm"

// TenantStore answers for one tenant (ADR 0089 decision 4): every statement
// it runs on users and user_identities carries the tenant, reads by primary
// key included, so an id from another tenant reads as missing rather than as
// that tenant's row. The caller names a tenant that exists; only the default
// tenant does until tenants can be created.
type TenantStore struct {
	s  *Store
	id TenantID
}

// InTenant is the store's handle on one tenant's accounts and external
// identities.
func (s *Store) InTenant(id TenantID) *TenantStore {
	return &TenantStore{s: s, id: id}
}

// Tenant is the tenant the handle answers for.
func (t *TenantStore) Tenant() TenantID { return t.id }

// defaultTenant is the handle the Store's account methods delegate to: their
// callers do not know of tenants yet, and every account is in the default
// tenant until tenants can be created (ADR 0089 decision 2).
func (s *Store) defaultTenant() *TenantStore { return s.InTenant(DefaultTenantID) }

// tenantUsers is db limited to the users of tenant.
func tenantUsers(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&User{}).Where("tenant_id = ?", tenant)
}

// tenantIdentities is db limited to the external identities of tenant.
func tenantIdentities(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&UserIdentity{}).Where("tenant_id = ?", tenant)
}

func (t *TenantStore) users(db *gorm.DB) *gorm.DB      { return tenantUsers(db, t.id) }
func (t *TenantStore) identities(db *gorm.DB) *gorm.DB { return tenantIdentities(db, t.id) }
