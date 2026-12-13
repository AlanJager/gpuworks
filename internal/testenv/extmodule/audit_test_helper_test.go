package extmodule

import "gpuworks.ai/gpuworks/internal/server/store"

// testAudit is the store.Audit this package's tests write with: an
// administrator's session in the default tenant.
var testAudit = store.Audit{Tenant: store.DefaultTenantID, ActorKind: store.AuditActorSession, ActorUserID: 1, ActorName: "admin", Action: "users.manage", RequestID: "rtest-1"}
