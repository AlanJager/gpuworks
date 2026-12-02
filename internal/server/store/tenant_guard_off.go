//go:build !tenantguard

package store

import "gorm.io/gorm"

// Without the tenantguard build tag the dynamic check of ADR 0094 decision 5
// (tenant_guard.go) is not compiled in: nothing is installed and nothing is
// skipped, so production statements carry no extra cost.

func uncheckedDB(db *gorm.DB) *gorm.DB { return db }

func installTenantGuard(*gorm.DB) {}
