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

// batchFileBeforeTenants is batch_files before migration 271
// (batch_tenants), as migration 187 creates it.
type batchFileBeforeTenants struct {
	ID        string    `gorm:"primaryKey;size:48;index:idx_batch_files_user_created,priority:3;index:idx_batch_files_created,priority:2"`
	UserID    uint      `gorm:"not null;default:0;index:idx_batch_files_user_created,priority:1"`
	APIKeyID  uint      `gorm:"not null;default:0"`
	Purpose   string    `gorm:"size:16;not null"`
	Filename  string    `gorm:"size:255;not null"`
	Bytes     int64     `gorm:"not null;default:0"`
	Lines     int       `gorm:"not null;default:0"`
	Endpoint  string    `gorm:"size:40;not null;default:''"`
	CreatedAt time.Time `gorm:"index:idx_batch_files_user_created,priority:2;index:idx_batch_files_created,priority:1"`
}

func (batchFileBeforeTenants) TableName() string { return "batch_files" }

// batchBeforeTenants is batches before migration 271, as migration 187
// creates it; priority_class is added by name by migration 215.
type batchBeforeTenants struct {
	ID               string    `gorm:"primaryKey;size:48;index:idx_batches_user_created,priority:3;index:idx_batches_created,priority:2"`
	UserID           uint      `gorm:"not null;default:0;index:idx_batches_user_created,priority:1"`
	APIKeyID         uint      `gorm:"not null;default:0"`
	Endpoint         string    `gorm:"size:40;not null"`
	InputFileID      string    `gorm:"size:48;not null;index"`
	OutputFileID     string    `gorm:"size:48;not null;default:''"`
	ErrorFileID      string    `gorm:"size:48;not null;default:''"`
	CompletionWindow string    `gorm:"size:8;not null"`
	ModelOverride    string    `gorm:"size:128;not null;default:''"`
	PriorityClass    string    `gorm:"size:64;not null;default:''"`
	Status           string    `gorm:"size:16;not null;index"`
	ErrorCode        string    `gorm:"size:64;not null;default:''"`
	ErrorMessage     string    `gorm:"size:512;not null;default:''"`
	Total            int       `gorm:"not null;default:0"`
	Completed        int       `gorm:"not null;default:0"`
	Failed           int       `gorm:"not null;default:0"`
	CheckpointOffset int64     `gorm:"not null;default:0"`
	CreatedAt        time.Time `gorm:"index:idx_batches_user_created,priority:2;index:idx_batches_created,priority:1"`
	ExpiresAt        time.Time `gorm:"not null"`
	InProgressAt     *time.Time
	FinalizingAt     *time.Time
	CompletedAt      *time.Time
	FailedAt         *time.Time
	ExpiredAt        *time.Time
	CancellingAt     *time.Time
	CancelledAt      *time.Time
}

func (batchBeforeTenants) TableName() string { return "batches" }
