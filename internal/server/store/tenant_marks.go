package store

import "gorm.io/gorm"

// The handles mark their statements for the dynamic check of ADR 0094
// decision 5. Here, without that check, they mark nothing, so production
// statements carry no extra cost.

func markTenant(db *gorm.DB, _ TenantID) *gorm.DB { return db }

func markAcrossTenants(db *gorm.DB) *gorm.DB { return db }

