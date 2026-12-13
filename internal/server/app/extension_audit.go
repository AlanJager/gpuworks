package app

import (
	"context"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The audit events as a compiled module reaches them (ADR 0104 decisions 5
// and 7): it appends events of its own actions with its writes, reads the
// events of the tenant of the request it serves, and, as a module compiled
// into the build, may page through the whole chain to sign or forward it.

// Audit is the audit of the module's action (<module>.<verb>) in ctx: in a
// write request the core forwarded to the module, the request's caller,
// tenant, address, credential and request id, on behalf of the module;
// outside a request, the module itself (actor kind extension) in the
// default tenant. Hand it to Tables().WriteAudited, which refuses an action
// that is not the module's (AUDIT_ACTION_NOT_OWNED). An event the module
// appends in a request keeps the core from adding a route-level one.
func (h *Host) Audit(ctx context.Context, action string) store.Audit {
	if a, ok := api.RequestAudit(ctx); ok {
		a.Action, a.OnBehalfOf = action, h.name
		return a
	}
	return store.Audit{Tenant: store.DefaultTenantID, ActorKind: store.AuditActorExtension, ActorName: h.name, Action: action, Mark: store.NewAuditMark()}
}

// AuditEvents is a page of the audit events of the tenant of the request ctx
// belongs to, newest first, without the chain's columns (ADR 0104 decision
// 7): the read is bound to the request the core forwarded to the module,
// whoever sent it, and a caller who is not a platform administrator sees an
// actor from outside the tenant named only as a platform administrator, and
// a filter by such an actor matches nothing
// (store.TenantStore.AuditEventsAsTenant). A caller without audit.read is
// refused with
// ACTION_NOT_ALLOWED, so a module cannot show the events to a member; a read
// outside a request with HOST_READ_CALLER_REQUIRED. The cursor is opaque.
func (h *Host) AuditEvents(ctx context.Context, f store.AuditFilter, cursor string, limit int) ([]store.AuditRecord, string, error) {
	claims, ok := auth.ClaimsFrom(ctx)
	if !ok {
		return nil, "", messages.HostReadCallerRequired("audit")
	}
	if !claims.May(auth.ActionAuditRead) {
		return nil, "", messages.NewProductError(api.ErrorActionNotAllowed, "this action is not allowed to the caller",
			map[string]any{"action": auth.ActionAuditRead.Name()})
	}
	tenant := store.TenantID(claims.TenantID)
	if tenant == 0 {
		tenant = store.DefaultTenantID
	}
	// A tenant's read takes neither of the platform administrator's
	// filters.
	f.ClientAddr, f.CredentialRef = "", ""
	t := h.st.InTenant(tenant)
	if !claims.PlatformAdministrator() {
		// As the core's own read answers a tenant's reader: an actor from
		// outside the tenant is named only as a platform administrator,
		// and filtering by one matches nothing.
		return t.AuditEventsAsTenant(ctx, f, cursor, limit)
	}
	page, err := t.AuditEvents(ctx, f, cursor, limit)
	if err != nil {
		return nil, "", err
	}
	out := make([]store.AuditRecord, 0, len(page.Events))
	for _, ev := range page.Events {
		out = append(out, ev.Record())
	}
	return out, page.Next, nil
}

// AuditEventsAcrossTenants pages through the chain in id order after the id
// after, at most limit events (never above 200), every tenant's and with the
// chain's columns, for a module that signs or forwards the audit events.
// Compiled into the build is the grant (ADR 0103 decision 4); no request is
// needed.
func (h *Host) AuditEventsAcrossTenants(ctx context.Context, after uint64, limit int) ([]store.AuditEvent, error) {
	return h.st.AuditChainAcrossTenants(ctx, after, limit)
}
