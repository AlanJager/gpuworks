package store

import "time"

// TenantID names a tenant (ADR 0089).
type TenantID uint

// DefaultTenantID is the tenant every installation has from the start
// (ADR 0089 decision 2). A row written without a tenant belongs to it, so an
// installation with this one tenant behaves as it did before tenants existed.
const DefaultTenantID TenantID = 1

// DefaultTenantSlug is the slug of DefaultTenantID.
const DefaultTenantSlug = "default"

// Tenant is the ownership scope of core rows (ADR 0089): an account and the
// identities linked to it belong to exactly one tenant. The default tenant is
// written by migration 254 and never removed, because a scope that can
// disappear would orphan what it owns.
type Tenant struct {
	ID   TenantID `gorm:"primaryKey"`
	Slug string   `gorm:"uniqueIndex;size:64;not null"`
	Name string   `gorm:"size:128;not null"`
	// CreatedAt is when the tenant was made. There is no UpdatedAt: nothing
	// edits a tenant yet.
	CreatedAt time.Time
}
