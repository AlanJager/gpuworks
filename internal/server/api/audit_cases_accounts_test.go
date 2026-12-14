package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/mfa"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The audit cases of the accounts, their credentials (platform tokens, API
// keys), the priority classes and the platform settings.
var auditCasesAccounts = map[string]auditCase{
	"POST /api/v1/users/{id}/disable": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/disable", u.ID), ""), userObject(u)
	}},
	// A write records an event only when it changes the account: the
	// account is disabled, locked or holding a key before it is enabled,
	// unlocked or has its keys revoked.
	"POST /api/v1/users/{id}/enable": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		if err := rig.st.DB().Model(u).Update("disabled_at", time.Now().UTC()).Error; err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/enable", u.ID), ""), userObject(u)
	}},
	"POST /api/v1/users/{id}/lock": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/lock", u.ID), `{"reason":"security"}`), userObject(u)
	}},
	"POST /api/v1/users/{id}/unlock": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		if err := rig.st.DB().Model(u).Updates(map[string]any{"locked_at": time.Now().UTC(), "lock_reason": store.LockReasonAdmin}).Error; err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/unlock", u.ID), ""), userObject(u)
	}},
	"POST /api/v1/users/{id}/revoke-api-keys": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		if _, err := rig.st.InTenant(store.DefaultTenantID).CreateAPIKey("carol-key", u.ID); err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/revoke-api-keys", u.ID), ""), userObject(u)
	}},
	// Only an account with a second factor changes, so carol holds one; the
	// reset deletes the method's material by factor id, so none is needed.
	"POST /api/v1/users/{id}/mfa/reset": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		if err := rig.st.DB().Create(&store.MFAFactor{TenantID: store.DefaultTenantID, UserID: u.ID, Method: string(mfa.MethodTOTP), CreatedAt: time.Now().UTC()}).Error; err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/mfa/reset", u.ID), ""), userObject(u)
	}},
	// The event names the account, never the display name (ADR 0135
	// decision 5).
	"PUT /api/v1/users/{id}/display-name": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		return rig.request(http.MethodPut, fmt.Sprintf("/api/v1/users/%d/display-name", u.ID), `{"display_name":"`+auditSentinel+`"}`), userObject(u)
	}},
	"POST /api/v1/users/{id}/identities": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		// The subject is the identity source's id of a person: never
		// recorded (ADR 0104 decision 1).
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/identities", u.ID), `{"source":"acme","subject":"`+auditSentinel+`"}`), userObject(u)
	}},
	// An audited read (ADR 0104 decision 4): its event, appended after the
	// verification, names the row it started at.
	"POST /api/v1/audit-events/verify": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		return rig.request(http.MethodPost, "/api/v1/audit-events/verify", `{}`), store.AuditObject{Kind: store.AuditObjectAuditEvent, ID: "1"}
	}},
	// Platform tokens: named by id and name, never the token.
	"POST /api/v1/platform-tokens": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/platform-tokens", `{"name":"ci","scope":"read"}`)
		var out struct {
			Item struct {
				ID uint `json:"id"`
			} `json:"item"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, store.AuditObject{Kind: store.AuditObjectPlatformToken, ID: fmt.Sprint(out.Item.ID), Name: "ci"}
	}},
	"DELETE /api/v1/platform-tokens/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		_, row, err := rig.st.InTenant(store.DefaultTenantID).CreatePlatformToken(testAudit, rig.adminID, "ci", store.PlatformTokenRead, nil)
		if err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/platform-tokens/%d", row.ID), ""),
			store.AuditObject{Kind: store.AuditObjectPlatformToken, ID: fmt.Sprint(row.ID), Name: "ci"}
	}},
	// Tenants: platform data, recorded in the default tenant by id and slug.
	// The creation needs a tenant capacity in force (ADR 0136 decision
	// 11.4); this one sets no limit.
	"POST /api/v1/tenants": {deps: withTenantCapacity, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/tenants", `{"slug":"east","name":"East"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectTenant, ID: createdID(rec), Name: "east"}
	}},
	"PATCH /api/v1/tenants/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		created, err := rig.st.CreateTenant(context.Background(), testAudit, store.NewTenant{Slug: "east", Name: "East"}, func() *store.TenantLimit { return nil })
		if err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprint(created.Tenant.ID)
		return rig.request(http.MethodPatch, "/api/v1/tenants/"+id, `{"name":"East branch"}`),
			store.AuditObject{Kind: store.AuditObjectTenant, ID: id, Name: "east"}
	}},
	// API keys: named by prefix and name, never the key.
	"POST /api/v1/apikeys": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/apikeys", `{"name":"client"}`)
		var out struct {
			Key string `json:"key"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, store.AuditObject{Kind: store.AuditObjectAPIKey, ID: auth.PrefixOf(out.Key), Name: "client"}
	}},
	"DELETE /api/v1/apikeys/{prefix}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		prefix := rig.apiKey(t, "client")
		return rig.request(http.MethodDelete, "/api/v1/apikeys/"+prefix, ""), store.AuditObject{Kind: store.AuditObjectAPIKey, ID: prefix, Name: "client"}
	}},
	"PUT /api/v1/apikeys/{prefix}/scope": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		prefix := rig.apiKey(t, "client")
		return rig.request(http.MethodPut, "/api/v1/apikeys/"+prefix+"/scope", `{"all_deployments":true}`),
			store.AuditObject{Kind: store.AuditObjectAPIKey, ID: prefix, Name: "client"}
	}},
	"PUT /api/v1/apikeys/{prefix}/priority": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		prefix := rig.apiKey(t, "client")
		return rig.request(http.MethodPut, "/api/v1/apikeys/"+prefix+"/priority", `{"class":"","policy":""}`),
			store.AuditObject{Kind: store.AuditObjectAPIKey, ID: prefix, Name: "client"}
	}},
	// Priority classes: platform data, named by class name.
	"POST /api/v1/priority-classes": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		return rig.request(http.MethodPost, "/api/v1/priority-classes", `{"name":"gold","value":50}`), priorityObject("gold")
	}},
	"PUT /api/v1/priority-classes/{name}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rig.priorityClass(t, "gold")
		return rig.request(http.MethodPut, "/api/v1/priority-classes/gold", `{"display_name":"Gold"}`), priorityObject("gold")
	}},
	"DELETE /api/v1/priority-classes/{name}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rig.priorityClass(t, "gold")
		return rig.request(http.MethodDelete, "/api/v1/priority-classes/gold", ""), priorityObject("gold")
	}},
	"PUT /api/v1/priority-classes/{name}/default": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rig.priorityClass(t, "gold")
		return rig.request(http.MethodPut, "/api/v1/priority-classes/gold/default", ""), priorityObject("gold")
	}},
	// Settings: platform data, named by key.
	"PUT /api/v1/settings/{key}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		return rig.request(http.MethodPut, "/api/v1/settings/mcp.enabled", `true`), settingObject("mcp.enabled")
	}},
	"PATCH /api/v1/security/settings": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		return rig.request(http.MethodPatch, "/api/v1/security/settings", `{"playground_preview_network":true}`), settingObject(store.SettingSecurityPolicy.String())
	}},
	"PATCH /api/v1/branding": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		return rig.request(http.MethodPatch, "/api/v1/branding", `{"product_name":"Acme GPU"}`), settingObject(store.SettingBranding.String())
	}},
	"PUT /api/v1/data-retention": {deps: withStoreRetention, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		return rig.request(http.MethodPut, "/api/v1/data-retention", retentionBodyBeforeAudit), settingObject(store.SettingDataRetention.String())
	}},
	"PUT /api/v1/mcp/settings": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		return rig.request(http.MethodPut, "/api/v1/mcp/settings", `{"enabled":true}`), settingObject(store.SettingMCPEnabled.String())
	}},
	"PUT /api/v1/telemetry/export": {deps: withStoreTelemetry, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		return rig.request(http.MethodPut, "/api/v1/telemetry/export", `{"enabled":false,"endpoint":"http://collector.example:4318","headers":[{"name":"Authorization","value":"`+auditSentinel+`"}]}`),
			settingObject(store.SettingTelemetryExport.String())
	}},
	"DELETE /api/v1/users/{id}/identities/{identityID}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		link, err := rig.st.LinkIdentity(testAudit, u.ID, "acme", auditSentinel)
		if err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/users/%d/identities/%d", u.ID, link.ID), ""), userObject(u)
	}},
}
