//go:build cloudgpu

package l4

import "gpuworks.ai/gpuworks/internal/server/store"

// testAudit is the store.Audit this package's fixtures write with: an
// administrator's session in the default tenant.
var testAudit = store.Audit{Tenant: store.DefaultTenantID, ActorKind: store.AuditActorSession, ActorUserID: 1, ActorName: "admin", Action: "models.distribute", RequestID: "rtest-1"}
