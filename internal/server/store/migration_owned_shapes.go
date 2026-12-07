package store

import "time"

// The shapes of the other tenant-owned tables that store their tenant (ADR
// 0099 decision 3) as the migrations before each one's rebuild create and
// extend them, frozen for the reason migration_resource_shapes.go gives for
// deployments and instances: those migrations once ran AutoMigrate on the
// live entities, which now carry tenant_id with no default, and SQLite
// refuses to add such a column to a table that has rows. A historical
// migration that ran AutoMigrate on the entity runs it on the shape
// instead, so a new database and an upgraded one reach the rebuild in the
// same shape and leave it with the same schema. They never change again.
// Like those shapes, they give their columns no SQL type of their own, for
// the reason migration_resource_shapes.go gives.

// apiKeyBeforeTenants is api_keys before migration 270 (api_key_tenants).
// The baseline creates it; revoked_at (migration 169), restricted (193) and
// the priority columns (214) are added by name.
type apiKeyBeforeTenants struct {
	ID                     uint   `gorm:"primaryKey"`
	Name                   string `gorm:"size:128"`
	Prefix                 string `gorm:"uniqueIndex;size:16"`
	Hash                   string `gorm:"size:256"`
	UserID                 uint   `gorm:"index"`
	CreatedAt              time.Time
	LastUsed               *time.Time
	RevokedAt              *time.Time
	Restricted             bool
	PriorityClassID        *uint  `gorm:"index"`
	PriorityCeilingClassID *uint  `gorm:"index"`
	PriorityPolicy         string `gorm:"size:16;not null;default:''"`
}

func (apiKeyBeforeTenants) TableName() string { return "api_keys" }
