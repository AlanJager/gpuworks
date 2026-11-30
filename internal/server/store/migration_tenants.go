package store

import (
	"time"

	"gorm.io/gorm"
)

// Index names migration 254 replaces and adds (ADR 0089).
const (
	legacyUsernameIndex       = "idx_users_username"
	tenantUsernameIndex       = "idx_users_tenant_username"
	legacyIdentityIndex       = "idx_user_identities_source_subject"
	tenantIdentityIndex       = "idx_user_identities_tenant_source_subject"
	legacyIdentitySourceIndex = "idx_user_identities_source"
	tenantIdentitySourceIndex = "idx_user_identities_tenant_source"
)

// addTenants creates tenants with the default tenant and gives users and
// user_identities their tenant (ADR 0089 decisions 2 and 3): every existing
// row lands in the default tenant through the column default, and the global
// unique keys become unique within a tenant. A new database already has the
// columns and the tenant indexes from the earlier migrations' entities, so
// there only the table, the row and the marker are written.
func addTenants(db *gorm.DB) error {
	if err := db.AutoMigrate(&Tenant{}); err != nil {
		return err
	}
	if err := db.Exec(`INSERT INTO tenants (id, slug, name, created_at) SELECT ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM tenants WHERE id = ?)`,
		DefaultTenantID, DefaultTenantSlug, "Default", time.Now().UTC(), DefaultTenantID).Error; err != nil {
		return err
	}
	if err := tenantColumn(db, &User{}, []string{legacyUsernameIndex}, []string{tenantUsernameIndex}); err != nil {
		return err
	}
	return tenantColumn(db, &UserIdentity{},
		[]string{legacyIdentityIndex, legacyIdentitySourceIndex},
		[]string{tenantIdentityIndex, tenantIdentitySourceIndex})
}

// tenantColumn adds tenant_id to model's table when it lacks it, drops the
// indexes the tenant replaces and creates the tenant ones. The new unique
// index is created after the old one is gone and every row holds the default
// tenant, so it cannot meet a duplicate the old one allowed.
func tenantColumn(db *gorm.DB, model any, drop, create []string) error {
	m := db.Migrator()
	if !m.HasTable(model) {
		return nil
	}
	if !m.HasColumn(model, "TenantID") {
		if err := m.AddColumn(model, "TenantID"); err != nil {
			return err
		}
	}
	for _, name := range drop {
		if m.HasIndex(model, name) {
			if err := m.DropIndex(model, name); err != nil {
				return err
			}
		}
	}
	for _, name := range create {
		if !m.HasIndex(model, name) {
			if err := m.CreateIndex(model, name); err != nil {
				return err
			}
		}
	}
	return nil
}
