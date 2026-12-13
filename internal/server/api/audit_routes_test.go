package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/agentupgrade"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

// The route coverage of the audit events (ADR 0104 decision 2): every core
// write route with an action appends exactly one ok event when its write
// succeeds, in the write's transaction, naming the route's action, the
// object, the actor and the tenant. A route either has a case here, or is
// on one of the closed lists: auditNoEffect (it changes nothing and touches
// nothing outside the server, decision 4), auditAfterEffect (its effect is
// outside the core database, so its event follows the effect, decision 3;
// TestEveryAfterEffectRouteAppendsItsEvent), or auditRoutesPending (not
// covered yet; the list only shrinks, budget audit_routes_pending).

// auditSentinel is put in every request's query string and headers, and in
// the bodies of the cases that carry a credential or a secret; it must not
// appear in any column of any event (ADR 0104 decision 1: request bodies,
// query strings, headers, tokens, keys and passwords are never recorded).
const auditSentinel = "sentinel-7f3a9c"

// auditCase makes one write route succeed on rig and says which object its
// event names.
type auditCase struct {
	// deps adds what the route needs to the rig's dependencies.
	deps func(*testing.T, *Deps)
	// do runs the request (through rig.request, which adds the sentinel)
	// after preparing what it needs, and returns the response and the
	// object the event must name.
	do func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject)
}

// auditRig is a router over a fresh store with an administrator signed in.
type auditRig struct {
	*tokenRig
	adminID uint
	// before is how many events there were when the last request was sent:
	// what a case prepared does not count.
	before int
}

func newAuditRig(t *testing.T, with ...func(*Deps)) *auditRig {
	t.Helper()
	rig := newTokenRig(t, with...)
	// Credentials the node access routes store are sealed.
	box, err := auth.NewSecretbox("audit-rig")
	if err != nil {
		t.Fatal(err)
	}
	rig.st.SetSecretbox(box)
	t.Cleanup(func() { _ = rig.st.Close() })
	admin, ok := rig.st.VerifyUser("admin", "gpuworks-test-password-2026")
	if !ok {
		t.Fatal("no admin")
	}
	return &auditRig{tokenRig: rig, adminID: admin.ID}
}

// request sends method path with body as the administrator's session, with
// the sentinel in the query string and the headers.
func (r *auditRig) request(method, path, body string) *httptest.ResponseRecorder {
	r.t.Helper()
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	req := httptest.NewRequest(method, path+sep+"audit_sentinel="+auditSentinel, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+r.session)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Audit-Sentinel", auditSentinel)
	r.before = len(r.events())
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	return rec
}

// sessionRef is the credential reference of the administrator's session.
func (r *auditRig) sessionRef() string {
	r.t.Helper()
	claims, err := r.signer.Verify(r.session)
	if err != nil {
		r.t.Fatal(err)
	}
	return auth.SessionRef(claims.SessionID)
}

// member creates a member account of the default tenant.
func (r *auditRig) member(name string) *store.User {
	r.t.Helper()
	u := &store.User{TenantID: store.DefaultTenantID, Username: name, Role: "user"}
	if err := r.st.DB().Create(u).Error; err != nil {
		r.t.Fatal(err)
	}
	return u
}

// events is every audit event, oldest first.
func (r *auditRig) events() []store.AuditEvent {
	r.t.Helper()
	var rows []store.AuditEvent
	if err := r.st.DB().Order("id").Find(&rows).Error; err != nil {
		r.t.Fatal(err)
	}
	return rows
}

func userObject(u *store.User) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectUser, ID: fmt.Sprint(u.ID), Name: u.Username, Tenant: u.TenantID}
}

// auditCases are the covered write routes, by "METHOD pattern".
var auditCases = map[string]auditCase{
	"POST /api/v1/users/{id}/disable": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/disable", u.ID), ""), userObject(u)
	}},
	"POST /api/v1/users/{id}/enable": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/enable", u.ID), ""), userObject(u)
	}},
	"POST /api/v1/users/{id}/lock": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/lock", u.ID), `{"reason":"security"}`), userObject(u)
	}},
	"POST /api/v1/users/{id}/unlock": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/unlock", u.ID), ""), userObject(u)
	}},
	"POST /api/v1/users/{id}/revoke-api-keys": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		u := rig.member("carol")
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/users/%d/revoke-api-keys", u.ID), ""), userObject(u)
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
	// Nodes: platform data, named by UUID and display name.
	"PATCH /api/v1/nodes/{uuid}/name": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.node(t)
		return rig.request(http.MethodPatch, "/api/v1/nodes/"+n.UUID+"/name", `{"name":"gpu-a"}`), store.AuditObject{Kind: store.AuditObjectNode, ID: n.UUID, Name: "gpu-a"}
	}},
	"PUT /api/v1/nodes/{uuid}/labels": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.node(t)
		return rig.request(http.MethodPut, "/api/v1/nodes/"+n.UUID+"/labels", `{"labels":{"zone":"a"}}`), nodeObject(n)
	}},
	"PUT /api/v1/nodes/{uuid}/scheduling": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.node(t)
		return rig.request(http.MethodPut, "/api/v1/nodes/"+n.UUID+"/scheduling", `{"scheduling":"cordoned"}`), nodeObject(n)
	}},
	"POST /api/v1/nodes/{uuid}/token/regenerate": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.node(t)
		return rig.request(http.MethodPost, "/api/v1/nodes/"+n.UUID+"/token/regenerate", ""), nodeObject(n)
	}},
	// Node access: the event names the node, never the credential.
	"PUT /api/v1/nodes/{uuid}/ssh": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.node(t)
		return rig.request(http.MethodPut, "/api/v1/nodes/"+n.UUID+"/ssh", `{"host":"gpu.example","port":22,"user":"ubuntu","password":"`+auditSentinel+`"}`), nodeObject(n)
	}},
	"DELETE /api/v1/nodes/{uuid}/ssh": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.node(t)
		if _, err := rig.st.SetNodeSSHCredential(n.UUID, "gpu.example", 22, "ubuntu", store.NodeSSHSecrets{Password: "x"}); err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodDelete, "/api/v1/nodes/"+n.UUID+"/ssh", ""), nodeObject(n)
	}},
	"PUT /api/v1/nodes/{uuid}/server-dial-address": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n, _, err := rig.st.CreateNodePending("dialed", "server_dial")
		if err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodPut, "/api/v1/nodes/"+n.UUID+"/server-dial-address", `{"host_address":"10.0.0.9"}`), nodeObject(n)
	}},
	"PUT /api/v1/nodes/{uuid}/server-url": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n, _, err := rig.st.CreateNodePending("dialing", "agent_dial")
		if err != nil {
			t.Fatal(err)
		}
		if err := rig.st.SetNodeServerURL(n.UUID, "http://old.example:8800"); err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodPut, "/api/v1/nodes/"+n.UUID+"/server-url", `{"server_url":"http://new.example:8800"}`), nodeObject(n)
	}},
	"PUT /api/v1/ssh-key": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		key, err := provision.GeneratePlatformKey("audit-test")
		if err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodPut, "/api/v1/ssh-key", `{"private_key_pem":`+strconv.Quote(key.PrivatePEM)+`}`),
			store.AuditObject{Kind: store.AuditObjectSSHKey, ID: key.Fingerprint, Name: key.Fingerprint}
	}},
	"POST /api/v1/ssh-key/rotate": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/ssh-key/rotate", "")
		var out struct {
			Fingerprint string `json:"fingerprint"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, store.AuditObject{Kind: store.AuditObjectSSHKey, ID: out.Fingerprint, Name: out.Fingerprint}
	}},
	"PUT /api/v1/mcp/settings": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		return rig.request(http.MethodPut, "/api/v1/mcp/settings", `{"enabled":true}`), settingObject(store.SettingMCPEnabled.String())
	}},
	// Pull settings: platform data. A login is named by its host and a
	// proxy entry by its id alone; never a password, token or user name.
	"POST /api/v1/pull/credentials": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/pull/credentials", `{"host":"ghcr.io","username":"robot","secret":"`+auditSentinel+`"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectPullCredential, ID: createdID(rec), Name: "ghcr.io"}
	}},
	"PUT /api/v1/pull/credentials/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.pullCredential(t)
		return rig.request(http.MethodPut, fmt.Sprintf("/api/v1/pull/credentials/%d", c.ID), `{"host":"ghcr.io","username":"robot2","secret":"`+auditSentinel+`"}`),
			store.AuditObject{Kind: store.AuditObjectPullCredential, ID: fmt.Sprint(c.ID), Name: "ghcr.io"}
	}},
	"DELETE /api/v1/pull/credentials/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.pullCredential(t)
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/pull/credentials/%d", c.ID), ""),
			store.AuditObject{Kind: store.AuditObjectPullCredential, ID: fmt.Sprint(c.ID), Name: "ghcr.io"}
	}},
	"POST /api/v1/pull/proxies": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/pull/proxies", `{"http_proxy":"http://proxy.example:3128","username":"robot","password":"`+auditSentinel+`"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectPullProxy, ID: createdID(rec)}
	}},
	"PUT /api/v1/pull/proxies/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.pullProxy(t)
		return rig.request(http.MethodPut, fmt.Sprintf("/api/v1/pull/proxies/%d", id), `{"http_proxy":"http://proxy.example:8080"}`),
			store.AuditObject{Kind: store.AuditObjectPullProxy, ID: fmt.Sprint(id)}
	}},
	"DELETE /api/v1/pull/proxies/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.pullProxy(t)
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/pull/proxies/%d", id), ""), store.AuditObject{Kind: store.AuditObjectPullProxy, ID: fmt.Sprint(id)}
	}},
	// A new order names each entry it orders (auditForms has two).
	"PUT /api/v1/pull/proxies/order": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.pullProxy(t)
		return rig.request(http.MethodPut, "/api/v1/pull/proxies/order", fmt.Sprintf(`{"ids":[%d]}`, id)),
			store.AuditObject{Kind: store.AuditObjectPullProxy, ID: fmt.Sprint(id)}
	}},
	"POST /api/v1/pull/source-rules": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/pull/source-rules", `{"match":"docker.io","endpoints":["m.example"],"allow_upstream":true}`)
		return rec, store.AuditObject{Kind: store.AuditObjectPullRule, ID: createdID(rec), Name: "docker.io"}
	}},
	"PUT /api/v1/pull/source-rules/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.pullRule(t)
		return rig.request(http.MethodPut, fmt.Sprintf("/api/v1/pull/source-rules/%d", id), `{"match":"ghcr.io","endpoints":["m.example"],"allow_upstream":true}`),
			store.AuditObject{Kind: store.AuditObjectPullRule, ID: fmt.Sprint(id), Name: "ghcr.io"}
	}},
	"DELETE /api/v1/pull/source-rules/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.pullRule(t)
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/pull/source-rules/%d", id), ""),
			store.AuditObject{Kind: store.AuditObjectPullRule, ID: fmt.Sprint(id), Name: "docker.io"}
	}},
	"PUT /api/v1/pull/source-rules/order": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.pullRule(t)
		return rig.request(http.MethodPut, "/api/v1/pull/source-rules/order", fmt.Sprintf(`{"ids":[%d]}`, id)),
			store.AuditObject{Kind: store.AuditObjectPullRule, ID: fmt.Sprint(id), Name: "docker.io"}
	}},
	"POST /api/v1/pull/sync-groups": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/pull/sync-groups", `{"name":"rack"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectSyncGroup, ID: createdID(rec), Name: "rack"}
	}},
	"PUT /api/v1/pull/sync-groups/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.syncGroup(t)
		return rig.request(http.MethodPut, fmt.Sprintf("/api/v1/pull/sync-groups/%d", id), `{"name":"rack-2"}`),
			store.AuditObject{Kind: store.AuditObjectSyncGroup, ID: fmt.Sprint(id), Name: "rack-2"}
	}},
	"DELETE /api/v1/pull/sync-groups/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.syncGroup(t)
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/pull/sync-groups/%d", id), ""),
			store.AuditObject{Kind: store.AuditObjectSyncGroup, ID: fmt.Sprint(id), Name: "rack"}
	}},
	// Cluster entries: platform data, named by UUID and name; never the
	// enrollment token.
	"POST /api/v1/kube/clusters": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/kube/clusters", `{"name":"k1","server_url":"https://gw.example"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectKubeCluster, ID: createdField(rec, "uuid"), Name: "k1"}
	}},
	"PUT /api/v1/kube/clusters/{uuid}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.kubeCluster(t, `{"name":"k1","server_url":"https://gw.example"}`)
		return rig.request(http.MethodPut, "/api/v1/kube/clusters/"+c.UUID, `{"name":"k2"}`), store.AuditObject{Kind: store.AuditObjectKubeCluster, ID: c.UUID, Name: "k2"}
	}},
	"PUT /api/v1/kube/clusters/{uuid}/pools": {deps: withKubeSource, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		providers, err := rig.st.ListProviders()
		if err != nil || len(providers) != 1 {
			t.Fatalf("providers: %v %v", providers, err)
		}
		c := rig.kubeCluster(t, fmt.Sprintf(`{"name":"k1","server_url":"https://gw.example","provider_id":%d,"provider_cluster_id":"c-gpu","provider_pool_ids":["np-1"]}`, providers[0].ID))
		return rig.request(http.MethodPut, "/api/v1/kube/clusters/"+c.UUID+"/pools", `{"provider_pool_ids":["np-ppu"]}`), kubeObject(c)
	}},
	"POST /api/v1/kube/clusters/{uuid}/revoke": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.kubeCluster(t, `{"name":"k1","server_url":"https://gw.example"}`)
		return rig.request(http.MethodPost, "/api/v1/kube/clusters/"+c.UUID+"/revoke", ""), kubeObject(c)
	}},
	"DELETE /api/v1/kube/clusters/{uuid}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.kubeCluster(t, `{"name":"k1","server_url":"https://gw.example"}`)
		return rig.request(http.MethodDelete, "/api/v1/kube/clusters/"+c.UUID, ""), kubeObject(c)
	}},
	"POST /api/v1/slurm/clusters": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/slurm/clusters", `{"name":"s1","server_url":"https://gw.example:8800"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectSlurmCluster, ID: createdField(rec, "uuid"), Name: "s1"}
	}},
	"PUT /api/v1/slurm/clusters/{uuid}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.slurmCluster(t)
		return rig.request(http.MethodPut, "/api/v1/slurm/clusters/"+c.UUID, `{"name":"s2"}`), store.AuditObject{Kind: store.AuditObjectSlurmCluster, ID: c.UUID, Name: "s2"}
	}},
	"POST /api/v1/slurm/clusters/{uuid}/revoke": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.slurmCluster(t)
		return rig.request(http.MethodPost, "/api/v1/slurm/clusters/"+c.UUID+"/revoke", ""), slurmObject(c)
	}},
	"DELETE /api/v1/slurm/clusters/{uuid}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.slurmCluster(t)
		return rig.request(http.MethodDelete, "/api/v1/slurm/clusters/"+c.UUID, ""), slurmObject(c)
	}},
	// Model services of the assistant: platform data, named by name; never
	// the key.
	"POST /api/v1/ai/configs": {deps: withAISecretbox, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/ai/configs", aiConfigBody)
		return rec, store.AuditObject{Kind: store.AuditObjectAIConfig, ID: createdID(rec), Name: "svc"}
	}},
	"PATCH /api/v1/ai/configs/{id}": {deps: withAISecretbox, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.aiConfig(t)
		return rig.request(http.MethodPatch, "/api/v1/ai/configs/"+id, `{"name":"svc2","api_key":"`+auditSentinel+`"}`),
			store.AuditObject{Kind: store.AuditObjectAIConfig, ID: id, Name: "svc2"}
	}},
	"DELETE /api/v1/ai/configs/{id}": {deps: withAISecretbox, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.aiConfig(t)
		return rig.request(http.MethodDelete, "/api/v1/ai/configs/"+id, ""), store.AuditObject{Kind: store.AuditObjectAIConfig, ID: id, Name: "svc"}
	}},
	// Images: platform data; a version is named by its reference, a series
	// by its name.
	"PATCH /api/v1/images/versions/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		img := rig.image(t)
		// Both fields in one request: one write, one event.
		return rig.request(http.MethodPatch, fmt.Sprintf("/api/v1/images/versions/%d", img.ID), `{"enabled":false,"registry_sources":["https://mirror.example/runner.tar"]}`),
			store.AuditObject{Kind: store.AuditObjectImage, ID: fmt.Sprint(img.ID), Name: img.ImageRef}
	}},
	"DELETE /api/v1/images/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		img := rig.image(t)
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/images/%d", img.ID), ""),
			store.AuditObject{Kind: store.AuditObjectImage, ID: fmt.Sprint(img.ID), Name: img.ImageRef}
	}},
	"PATCH /api/v1/images/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		series := rig.imageSeries(t)
		return rig.request(http.MethodPatch, fmt.Sprintf("/api/v1/images/%d", series.ID), `{"enabled":false}`),
			store.AuditObject{Kind: store.AuditObjectImageSeries, ID: fmt.Sprint(series.ID), Name: series.Name}
	}},
	"DELETE /api/v1/image-series/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		series := rig.imageSeries(t)
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/image-series/%d", series.ID), ""),
			store.AuditObject{Kind: store.AuditObjectImageSeries, ID: fmt.Sprint(series.ID), Name: series.Name}
	}},
	// Storages: platform data, named by name. The settings route names the
	// setting it changes.
	"POST /api/v1/storages": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/storages", `{"name":"nvme","type":"local","path":"/nvme/models"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectStorage, ID: createdID(rec), Name: "nvme"}
	}},
	"PATCH /api/v1/storages/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		st := rig.storage(t, &store.Storage{Name: "nvme", Type: proto.StorageLocal, Path: "/nvme/models", Enabled: true, AllNodes: true})
		return rig.request(http.MethodPatch, fmt.Sprintf("/api/v1/storages/%d", st.ID), `{"name":"nvme-2"}`),
			store.AuditObject{Kind: store.AuditObjectStorage, ID: fmt.Sprint(st.ID), Name: "nvme-2"}
	}},
	"DELETE /api/v1/storages/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		st := rig.storage(t, &store.Storage{Name: "nvme", Type: proto.StorageLocal, Path: "/nvme/models", Enabled: true, AllNodes: true})
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/storages/%d", st.ID), ""), storageObject(st)
	}},
	"PATCH /api/v1/storages/{id}/node-overrides": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.registeredNode(t)
		st := rig.storage(t, &store.Storage{Name: "shared", Type: proto.StorageNFSCache, Enabled: true, AllNodes: true, Export: "nfs:/shared", CacheMaxBytes: 500})
		return rig.request(http.MethodPatch, fmt.Sprintf("/api/v1/storages/%d/node-overrides", st.ID), `{"node_uuids":["`+n.UUID+`"],"cache_max_bytes":0}`), storageObject(st)
	}},
	"POST /api/v1/storages/{id}/cache/reconcile": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.registeredNode(t)
		st := rig.storage(t, &store.Storage{Name: "shared", Type: proto.StorageNFSCache, Enabled: true, AllNodes: true, Export: "nfs:/shared", CacheMaxBytes: 500})
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/storages/%d/cache/reconcile", st.ID), `{"mode":"trim","node_uuids":["`+n.UUID+`"]}`), storageObject(st)
	}},
	"PATCH /api/v1/storages/settings": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		return rig.request(http.MethodPatch, "/api/v1/storages/settings", `{"reserve_free_bytes":1073741824}`), settingObject(store.SettingStoragePolicy.String())
	}},
	// Networks: platform data, named by name. An attachment's writes name
	// its network; the management roles of a node name the node.
	"POST /api/v1/networks": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/networks", auditNetworkBody("store"))
		return rec, store.AuditObject{Kind: store.AuditObjectNetwork, ID: createdID(rec), Name: "store"}
	}},
	"PUT /api/v1/networks/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.network(t, auditNetworkBody("store"))
		return rig.request(http.MethodPut, "/api/v1/networks/"+id, auditNetworkBody("store-2")), store.AuditObject{Kind: store.AuditObjectNetwork, ID: id, Name: "store-2"}
	}},
	"DELETE /api/v1/networks/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.network(t, auditNetworkBody("store"))
		return rig.request(http.MethodDelete, "/api/v1/networks/"+id, ""), networkObject(id, "store")
	}},
	"POST /api/v1/networks/{id}/attachments": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.registeredNode(t)
		id := rig.network(t, auditNetworkBody("store"))
		return rig.request(http.MethodPost, "/api/v1/networks/"+id+"/attachments", `{"node_uuid":"`+n.UUID+`"}`), networkObject(id, "store")
	}},
	"PUT /api/v1/networks/{id}/attachments/{attachmentID}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.registeredNode(t)
		id := rig.network(t, auditNetworkBody("store"))
		att := rig.attachment(t, id, &store.NetworkAttachment{NodeID: n.ID})
		return rig.request(http.MethodPut, "/api/v1/networks/"+id+"/attachments/"+att, `{"interface":"eth1"}`), networkObject(id, "store")
	}},
	"PUT /api/v1/networks/{id}/attachments/{attachmentID}/label": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.network(t, auditNetworkBody("store"))
		att := rig.attachment(t, id, &store.NetworkAttachment{LabelKey: "pool", LabelValue: "a"})
		return rig.request(http.MethodPut, "/api/v1/networks/"+id+"/attachments/"+att+"/label", `{"label_key":"pool","label_value":"b"}`), networkObject(id, "store")
	}},
	"DELETE /api/v1/networks/{id}/attachments/{attachmentID}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.network(t, auditNetworkBody("store"))
		att := rig.attachment(t, id, &store.NetworkAttachment{LabelKey: "pool", LabelValue: "a"})
		return rig.request(http.MethodDelete, "/api/v1/networks/"+id+"/attachments/"+att, ""), networkObject(id, "store")
	}},
	"POST /api/v1/networks/{id}/attachments/batch": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		acceleratorNodes(t, &networkAPI{t: t, store: rig.st})
		id := rig.network(t, `{"name":"npu","roles":["compute"],"type":"accelerator_rdma"}`)
		return rig.request(http.MethodPost, "/api/v1/networks/"+id+"/attachments/batch", `{"node_uuids":["npu-1"]}`), networkObject(id, "npu")
	}},
	"POST /api/v1/networks/{id}/hcas": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		acceleratorNodes(t, &networkAPI{t: t, store: rig.st})
		id := rig.network(t, `{"name":"npu","roles":["compute"],"type":"accelerator_rdma"}`)
		if rec := rig.request(http.MethodPost, "/api/v1/networks/"+id+"/attachments/batch", `{"node_uuids":["npu-2"]}`); rec.Code != http.StatusOK {
			t.Fatalf("attach = %d %s", rec.Code, rec.Body)
		}
		return rig.request(http.MethodPost, "/api/v1/networks/"+id+"/hcas", `{"op":"add","node_uuid":"npu-2","hca":"npu6"}`), networkObject(id, "npu")
	}},
	// The management network has no row: id 0, without a name.
	"POST /api/v1/networks/{id}/tests": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		for uuid, ip := range map[string]string{"mgmt-a": "172.25.0.11", "mgmt-b": "172.25.0.12"} {
			if _, err := rig.st.RegisterNode(uuid, store.HashToken(uuid), uuid); err != nil {
				t.Fatal(err)
			}
			if err := rig.st.UpdateNodeStatus(uuid, proto.NodeStatus{Network: testManagement(ip)}); err != nil {
				t.Fatal(err)
			}
		}
		return rig.request(http.MethodPost, "/api/v1/networks/0/tests", `{"scope":"all"}`), store.AuditObject{Kind: store.AuditObjectNetwork, ID: "0"}
	}},
	"PUT /api/v1/nodes/{uuid}/management-roles": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.registeredNode(t)
		return rig.request(http.MethodPut, "/api/v1/nodes/"+n.UUID+"/management-roles", `{"roles_off":["compute"]}`), nodeObject(n)
	}},
	"PATCH /api/v1/nodes/management-roles": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.registeredNode(t)
		return rig.request(http.MethodPatch, "/api/v1/nodes/management-roles", `{"node_uuids":["`+n.UUID+`"],"deny":["compute"]}`), nodeObject(n)
	}},
	// Models: platform data, named by name.
	"POST /api/v1/models": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/models", `{"source":"huggingface","source_id":"Acme/Model","name":"acme-model","revision":"0123456789abcdef0123456789abcdef01234567","browser_metadata":true}`)
		return rec, store.AuditObject{Kind: store.AuditObjectModel, ID: createdID(rec), Name: "acme-model"}
	}},
	"POST /api/v1/models/quick-register": {deps: withoutModelMeta, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/models/quick-register", `{"source":"huggingface","source_id":"Acme/Quick","name":"quick"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectModel, ID: createdID(rec), Name: "quick"}
	}},
	"PATCH /api/v1/models/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		m := rig.model(t, &store.Model{Source: "local", SourceID: "shard-1", Name: "local-model"})
		return rig.request(http.MethodPatch, fmt.Sprintf("/api/v1/models/%d", m.ID), `{"source_id":"Acme/Local"}`), modelObject(m)
	}},
	"PATCH /api/v1/models/{id}/inference-config": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		m := rig.model(t, &store.Model{Source: "huggingface", SourceID: "acme/model", Revision: "main", Name: "model"})
		return rig.request(http.MethodPatch, fmt.Sprintf("/api/v1/models/%d/inference-config", m.ID), `{"operations":[{"type":"openai.chat"}],"input_modalities":["text"]}`), modelObject(m)
	}},
	"DELETE /api/v1/models/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		m := rig.model(t, &store.Model{Source: "huggingface", SourceID: "acme/model", Revision: "main", Name: "model"})
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/models/%d", m.ID), ""), modelObject(m)
	}},
	"POST /api/v1/models/batch-delete": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		m := rig.model(t, &store.Model{Source: "huggingface", SourceID: "acme/model", Revision: "main", Name: "model"})
		return rig.request(http.MethodPost, "/api/v1/models/batch-delete", fmt.Sprintf(`{"ids":[%d]}`, m.ID)), modelObject(m)
	}},
	// A node's cards and runtime: the events name the node. The agent's
	// answer comes first; the write and its event follow it.
	"PUT /api/v1/nodes/{uuid}/gpus/scheduling": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.gpuNode(t)
		return rig.request(http.MethodPut, "/api/v1/nodes/"+n.UUID+"/gpus/scheduling", `{"uuid":"GPU-audit","scheduling":"stopped"}`), nodeObject(n)
	}},
	"PATCH /api/v1/nodes/{uuid}/accelerator": {deps: withAgentAnswer(`{"accelerator":"auto"}`), do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.gpuNode(t)
		return rig.request(http.MethodPatch, "/api/v1/nodes/"+n.UUID+"/accelerator", `{"accelerator":"auto"}`), nodeObject(n)
	}},
	"PATCH /api/v1/nodes/{uuid}/runtime": {deps: withAgentAnswer(`{"runtime":"docker"}`), do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.gpuNode(t)
		return rig.request(http.MethodPatch, "/api/v1/nodes/"+n.UUID+"/runtime", `{"runtime":"docker"}`), nodeObject(n)
	}},
	// Inference templates a user imported: platform data, named by model id.
	"DELETE /api/v1/inference-templates": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		obj := rig.userTemplate(t, "acme/custom", "first")
		return rig.request(http.MethodDelete, "/api/v1/inference-templates?model_id=acme%2Fcustom", ""), obj
	}},
	"DELETE /api/v1/inference-templates/spec": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		obj := rig.userTemplate(t, "acme/custom", "first", "second")
		return rig.request(http.MethodDelete, "/api/v1/inference-templates/spec?model_id=acme%2Fcustom&spec=second", ""), obj
	}},
	"PUT /api/v1/telemetry/export": {deps: withStoreTelemetry, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		return rig.request(http.MethodPut, "/api/v1/telemetry/export", `{"enabled":false,"endpoint":"http://collector.example:4318","headers":[{"name":"Authorization","value":"`+auditSentinel+`"}]}`),
			settingObject(store.SettingTelemetryExport.String())
	}},
	// Cloud accounts: platform data, named by name; never the credentials.
	"POST /api/v1/providers": {deps: withTestProviders, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/providers", `{"kind":"api-test-provider","name":"cloud","api_key":"`+auditSentinel+`"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectProvider, ID: createdID(rec), Name: "cloud"}
	}},
	"PUT /api/v1/providers/{id}": {deps: withTestProviders, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.provider(t)
		return rig.request(http.MethodPut, "/api/v1/providers/"+id, `{"name":"cloud-2","api_key":"`+auditSentinel+`"}`), store.AuditObject{Kind: store.AuditObjectProvider, ID: id, Name: "cloud-2"}
	}},
	"DELETE /api/v1/providers/{id}": {deps: withTestProviders, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.provider(t)
		return rig.request(http.MethodDelete, "/api/v1/providers/"+id, ""), store.AuditObject{Kind: store.AuditObjectProvider, ID: id, Name: "cloud"}
	}},
	// Benchmark runs: named by name.
	"POST /api/v1/benchmarks": {deps: withBenchmarkGateway, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		node := rig.registeredNode(t)
		dep, err := rig.st.InTenant(store.DefaultTenantID).CreateDeploymentWithRequirements(&store.Deployment{Name: "managed", ModelID: benchmarkChatModel(t, rig.st, "managed").ID, ServedName: "managed-model", State: "active"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rig.st.CreateInstance(&store.Instance{UUID: "managed-instance", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning, APIPort: 31000, GPUIndexes: `[0]`}); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"name":"bench","target_kind":"instance","deployment_id":%d,"load_origin":"server","tokenizer_ref":%q,"dataset":{"kind":"random","input_tokens":8,"output_tokens":4},"mode":"grid","search":{"concurrency":[1],"isl":[8],"osl":[4],"requests_per_point_multiplier":1,"warmup_requests":1}}`, dep.ID, benchmarkArtifactTokenizer(t, rig.deps.Benchmarks.ArtifactDir))
		// The leader's executor runs the run, not the API: it stays pending.
		rec := rig.request(http.MethodPost, "/api/v1/benchmarks", body)
		return rec, store.AuditObject{Kind: store.AuditObjectBenchmark, ID: createdID(rec), Name: "bench"}
	}},
	"POST /api/v1/benchmarks/{id}/cancel": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		run := rig.benchmark(t, "pending")
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/benchmarks/%d/cancel", run.ID), ""), benchmarkObject(run)
	}},
	"DELETE /api/v1/benchmarks/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		run := rig.benchmark(t, "done")
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/benchmarks/%d", run.ID), ""), benchmarkObject(run)
	}},
	// Agent upgrade batches: named by id.
	"POST /api/v1/agent-upgrades": {deps: withAgentUpgrades, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/agent-upgrades", rig.agentUpgradeRequest(t))
		return rec, store.AuditObject{Kind: store.AuditObjectAgentUpgrade, ID: createdID(rec)}
	}},
	"POST /api/v1/agent-upgrades/{id}/stop": {deps: withAgentUpgrades, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.agentUpgrade(t)
		return rig.request(http.MethodPost, "/api/v1/agent-upgrades/"+id+"/stop", ""), store.AuditObject{Kind: store.AuditObjectAgentUpgrade, ID: id}
	}},
	"POST /api/v1/agent-upgrades/{id}/items/{uuid}/release": {deps: withAgentUpgrades, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.agentUpgrade(t)
		if err := rig.st.DB().Model(&store.AgentUpgradeItem{}).Where("node_uuid = ?", "upgrade-a").Update("phase", "unconfirmed").Error; err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodPost, "/api/v1/agent-upgrades/"+id+"/items/upgrade-a/release", `{"note":"checked the process ended"}`),
			store.AuditObject{Kind: store.AuditObjectAgentUpgrade, ID: id}
	}},
	"POST /api/v1/models/local": {deps: withLocalModelAgent, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		if _, err := rig.st.RegisterNode("node-local", store.HashToken("t"), "local"); err != nil {
			t.Fatal(err)
		}
		rec := rig.request(http.MethodPost, "/api/v1/models/local", `{"node_uuid":"node-local","path":"/models/Qwen2","name":"Qwen Two"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectModel, ID: createdID(rec), Name: "Qwen Two"}
	}},
	"POST /api/v1/models/{id}/register-path": {deps: withLocalModelAgent, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		if _, err := rig.st.RegisterNode("node-local", store.HashToken("t"), "local"); err != nil {
			t.Fatal(err)
		}
		m := rig.model(t, &store.Model{Source: "local", SourceID: "qwen2", Name: "qwen2"})
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/models/%d/register-path", m.ID), `{"node_uuid":"node-local","path":"/models/Qwen2"}`), modelObject(m)
	}},
	"POST /api/v1/models/register-url": {deps: withURLModels, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/models/register-url", fmt.Sprintf(`{"source_url":%q,"source_id":"Acme/Url","name":"url-model"}`, urlModelDirectory(t)))
		return rec, store.AuditObject{Kind: store.AuditObjectModel, ID: createdID(rec), Name: "url-model"}
	}},
	"POST /api/v1/models/{id}/download/cancel": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		node, err := rig.st.RegisterNode("node-dl", store.HashToken("t"), "dl")
		if err != nil {
			t.Fatal(err)
		}
		m := rig.model(t, &store.Model{Source: "huggingface", SourceID: "acme/dl", Revision: "main", Name: "dl"})
		storageID := rig.st.DefaultLocalStorageID()
		if _, err := rig.st.PrepareModelDownload(store.FileRef{ModelID: m.ID, StorageID: storageID, NodeID: node.ID}, "acme/dl"); err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/models/%d/download/cancel", m.ID), fmt.Sprintf(`{"storage_id":%d,"node_uuid":%q}`, storageID, node.UUID)), modelObject(m)
	}},
	"POST /api/v1/models/{id}/metadata/refresh": {deps: withModelMeta, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		m := rig.model(t, &store.Model{Source: "huggingface", SourceID: "acme/model", Revision: "main", Name: "model"})
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/models/%d/metadata/refresh", m.ID), `{}`), modelObject(m)
	}},
	// Importing and cloning user templates: one event per template written.
	"POST /api/v1/inference-templates/import": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/inference-templates/import", auditTemplateYAML)
		return rec, rig.templateObject(t, "acme/flat")
	}},
	"POST /api/v1/inference-templates/clone": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		if err := rig.st.ReconcileInferenceCatalog([]store.InferenceModel{flatAPIFixture("acme/org/model", "balanced")}); err != nil {
			t.Fatal(err)
		}
		rec := rig.request(http.MethodPost, "/api/v1/inference-templates/clone", `{"source_model_id":"acme/org/model","model_id":"me/editable"}`)
		return rec, rig.templateObject(t, "me/editable")
	}},
	"POST /api/v1/nodes": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/nodes", `{"name":"gpu-new","server_url":"https://gw.example:8800"}`)
		var out struct {
			Node struct {
				UUID string `json:"uuid"`
			} `json:"node"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, store.AuditObject{Kind: store.AuditObjectNode, ID: out.Node.UUID, Name: "gpu-new"}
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

// writeRoutesWithAction lists every core route that is not a read and names
// an action, as the route inventory prints them ("METHOD pattern").
func writeRoutesWithAction(t *testing.T) map[string]string {
	t.Helper()
	d := Deps{}
	withEveryCoreMount(&d)
	routes, err := RouteInventory(Router(d))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, line := range routes {
		method, rest, _ := strings.Cut(line, " ")
		pattern, tail, _ := strings.Cut(rest, " ")
		switch method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			continue
		}
		action, ok := strings.CutPrefix(strings.Trim(tail, "[]"), "action=")
		if !ok {
			continue
		}
		out[method+" "+pattern] = action
	}
	return out
}

// TestEveryWriteRouteAppendsAuditEvent: each covered write route appends
// exactly one ok event naming its action, object, actor and tenant, with the
// request's client address, credential and id, and nothing of the
// request's body, query or headers; every other write route is on a closed
// list.
//
//	go test -tags tenantguard ./internal/server/api -run TestEveryWriteRouteAppendsAuditEvent
func TestEveryWriteRouteAppendsAuditEvent(t *testing.T) {
	routes := writeRoutesWithAction(t)
	listed := map[string]string{}
	for name, list := range map[string][]string{
		"auditCases":         auditKeys(auditCases),
		"auditNoEffect":      auditKeys(auditNoEffect),
		"auditAfterEffect":   auditKeys(auditAfterEffect),
		"auditRoutesPending": auditRoutesPending,
	} {
		for _, route := range list {
			if _, ok := routes[route]; !ok {
				t.Errorf("%s names %q, which is not a write route with an action", name, route)
			}
			if other, ok := listed[route]; ok {
				t.Errorf("%q is on both %s and %s", route, other, name)
			}
			listed[route] = name
		}
	}
	for route := range routes {
		if _, ok := listed[route]; !ok {
			t.Errorf("write route %q has no audit case and is on no list: add a case to auditCases", route)
		}
	}
	for route, reason := range auditNoEffect {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("auditNoEffect %q gives no reason", route)
		}
	}
	for _, route := range auditSortedKeys(auditCases) {
		c := auditCases[route]
		t.Run(route, func(t *testing.T) {
			var with []func(*Deps)
			if c.deps != nil {
				with = append(with, func(d *Deps) { c.deps(t, d) })
			}
			rig := newAuditRig(t, with...)
			rec, want := c.do(t, rig)
			before := rig.before
			if rec.Code < 200 || rec.Code > 299 {
				t.Fatalf("the write did not succeed: %d %s", rec.Code, rec.Body)
			}
			all := rig.events()
			if len(all) != before+1 {
				t.Fatalf("%d events appended, want 1: %+v", len(all)-before, all[before:])
			}
			assertAuditEvent(t, rig, all[before], routes[route], want)
			assertNoSentinel(t, all)
		})
	}
}

// assertAuditEvent checks ev is the administrator's ok event of action on
// want, sent from the test request's address with its session.
func assertAuditEvent(t *testing.T, rig *auditRig, ev store.AuditEvent, action string, want store.AuditObject) {
	t.Helper()
	tenant := want.Tenant
	if tenant == 0 {
		tenant = store.DefaultTenantID
	}
	got := []any{ev.Action, ev.Result, ev.Code, ev.TenantID, ev.ActorKind, actorUserText(ev.ActorUserID), ev.ActorName,
		deref(ev.ObjectKind), deref(ev.ObjectID), deref(ev.ObjectName), deref(ev.ClientAddr), ev.PeerAddr, deref(ev.CredentialRef), ev.OnBehalfOf}
	exp := []any{action, store.AuditResultOK, (*string)(nil), tenant, store.AuditActorSession, fmt.Sprint(rig.adminID), "admin",
		want.Kind, want.ID, want.Name, "192.0.2.1", (*string)(nil), rig.sessionRef(), (*string)(nil)}
	if !reflect.DeepEqual(got, exp) {
		t.Fatalf("event\n got %v\nwant %v", got, exp)
	}
	if ev.RequestID == nil || *ev.RequestID == "" {
		t.Fatal("the event has no request id")
	}
}

// assertNoSentinel fails when the sentinel appears in any column of any
// event.
func assertNoSentinel(t *testing.T, events []store.AuditEvent) {
	t.Helper()
	for _, ev := range events {
		if s := fmt.Sprintf("%+v", ev); strings.Contains(s, auditSentinel) {
			t.Fatalf("event %d records the request's sentinel: %s", ev.ID, s)
		}
		for _, p := range []*string{ev.OnBehalfOf, ev.ObjectKind, ev.ObjectID, ev.ObjectName, ev.Code, ev.RequestID, ev.ClientAddr, ev.PeerAddr, ev.CredentialRef} {
			if p != nil && strings.Contains(*p, auditSentinel) {
				t.Fatalf("event %d records the request's sentinel", ev.ID)
			}
		}
	}
}

func actorUserText(p *uint) string {
	if p == nil {
		return ""
	}
	return fmt.Sprint(*p)
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func auditKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func auditSortedKeys[V any](m map[string]V) []string {
	out := auditKeys(m)
	sort.Strings(out)
	return out
}

// apiKey creates a key of the administrator and returns its prefix.
func (r *auditRig) apiKey(t *testing.T, name string) string {
	t.Helper()
	full, err := r.st.InTenant(store.DefaultTenantID).CreateAPIKey(name, r.adminID)
	if err != nil {
		t.Fatal(err)
	}
	return auth.PrefixOf(full)
}

// priorityClass creates an administrator's class name.
func (r *auditRig) priorityClass(t *testing.T, name string) {
	t.Helper()
	if err := r.st.CreatePriorityClass(testAudit, &store.PriorityClass{Name: name, Value: 50}); err != nil {
		t.Fatal(err)
	}
}

func priorityObject(name string) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectPriorityClass, ID: name, Name: name}
}

func settingObject(key string) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectSetting, ID: key, Name: key}
}

// storeRetention is the data retention service over the store alone: what
// the API's write reaches, without the statistics it applies to.
type storeRetention struct {
	fakeAnalytics
	st *store.Store
}

func (s *storeRetention) SetRetention(a store.Audit, in dto.DataRetention) (dto.DataRetentionView, error) {
	r := store.DefaultDataRetention(72*time.Hour, "UTC")
	r.MetricsHours, r.LogsHours, r.AuditDays = in.MetricsHours, in.LogsHours, in.AuditDays
	if r.AuditDays == 0 {
		r.AuditDays = store.DefaultAuditDays
	}
	return dto.DataRetentionView{Value: in}, s.st.SetDataRetentionAudited(a, r)
}

func withStoreRetention(_ *testing.T, d *Deps) { d.Analytics = &storeRetention{st: d.Store} }

// node registers a node named "gpu-node".
func (r *auditRig) node(t *testing.T) *store.Node {
	t.Helper()
	n, _, err := r.st.CreateNodePending("gpu-node")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// nodeObject is n as its events name it: its display name, or its hostname
// until it has one.
func nodeObject(n *store.Node) store.AuditObject {
	name := n.Name
	if name == "" {
		name = n.Hostname
	}
	return store.AuditObject{Kind: store.AuditObjectNode, ID: n.UUID, Name: name}
}

// createdID is the id of the item a create answered, as text: top-level
// "id", or "item.id".
func createdID(rec *httptest.ResponseRecorder) string {
	var out struct {
		ID   uint `json:"id"`
		Item struct {
			ID uint `json:"id"`
		} `json:"item"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.ID == 0 {
		out.ID = out.Item.ID
	}
	return fmt.Sprint(out.ID)
}

func (r *auditRig) pullCredential(t *testing.T) store.SourceCredentialView {
	c, err := r.st.PutSourceCredential(testAudit, 0, "ghcr.io", "robot", "x")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (r *auditRig) pullProxy(t *testing.T) uint {
	p, err := r.st.CreatePullProxy(testAudit, store.PullProxySpec{HTTPProxy: "http://proxy.example:3128"}, "")
	if err != nil {
		t.Fatal(err)
	}
	return p.ID
}

func (r *auditRig) pullRule(t *testing.T) uint {
	rule, err := r.st.CreatePullSourceRule(testAudit, store.PullSourceRuleSpec{Match: "docker.io", Endpoints: []string{"m.example"}, AllowUpstream: true})
	if err != nil {
		t.Fatal(err)
	}
	return rule.ID
}

func (r *auditRig) syncGroup(t *testing.T) uint {
	g, err := r.st.CreateSyncGroup(testAudit, store.SyncGroupSpec{Name: "rack"})
	if err != nil {
		t.Fatal(err)
	}
	return g.ID
}

// createdField is the text field key of the object a create answered.
func createdField(rec *httptest.ResponseRecorder, key string) string {
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	v, _ := out[key].(string)
	return v
}

// kubeCluster creates a cluster entry through the API, with its defaults.
func (r *auditRig) kubeCluster(t *testing.T, body string) *store.KubeCluster {
	rec := r.request(http.MethodPost, "/api/v1/kube/clusters", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	out, err := r.st.KubeClusterByUUID(createdField(rec, "uuid"))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func kubeObject(c *store.KubeCluster) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectKubeCluster, ID: c.UUID, Name: c.Name}
}

// slurmCluster creates a cluster entry through the API, with its defaults.
func (r *auditRig) slurmCluster(t *testing.T) *store.SlurmCluster {
	rec := r.request(http.MethodPost, "/api/v1/slurm/clusters", `{"name":"s1","server_url":"https://gw.example:8800"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	out, err := r.st.SlurmClusterByUUID(createdField(rec, "uuid"))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func slurmObject(c *store.SlurmCluster) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectSlurmCluster, ID: c.UUID, Name: c.Name}
}

// withKubeSource adds a cloud account whose cluster c-gpu has the node
// pools np-1 and np-ppu, as the kube source tests' fake API serves them.
func withKubeSource(t *testing.T, d *Deps) {
	box, err := auth.NewSecretbox("audit-kube-source")
	if err != nil {
		t.Fatal(err)
	}
	fake := &objectAPI{objects: map[string]bool{}}
	drv := &apiClusterDriver{kubeconfig: objectAPIKubeconfig(t, fake)}
	provider.Register(drv)
	svc := provider.NewService(d.Store, box)
	if _, err := svc.Add(context.Background(), testAudit, drv.Name(), "ali", provider.Credentials{APIKey: "k"}); err != nil {
		t.Fatal(err)
	}
	d.Providers = svc
}

// aiConfigBody creates a model service named svc whose key is the sentinel.
const aiConfigBody = `{"name":"svc","preset":"custom","base_url":"https://llm.example.com/v1","api_key":"` + auditSentinel + `","model":"m"}`

func withAISecretbox(t *testing.T, d *Deps) {
	box, err := auth.NewSecretbox("audit-ai")
	if err != nil {
		t.Fatal(err)
	}
	d.AISecretbox = box
}

// aiConfig creates a model service through the API and returns its id.
func (r *auditRig) aiConfig(t *testing.T) string {
	rec := r.request(http.MethodPost, "/api/v1/ai/configs", aiConfigBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	return createdID(rec)
}

// image is a custom image version, which may be edited and deleted.
func (r *auditRig) image(t *testing.T) *store.Image {
	img, err := r.st.UpsertImage(&store.Image{Name: "runner", ImageRef: "fixture/runner:v1", Engine: "vllm", Source: "custom", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// imageSeries is the series of rig.image.
func (r *auditRig) imageSeries(t *testing.T) *store.ImageSeries {
	series, err := r.st.GetImageSeries(r.image(t).SeriesID)
	if err != nil {
		t.Fatal(err)
	}
	return series
}

func (r *auditRig) storage(t *testing.T, row *store.Storage) *store.Storage {
	st, err := r.st.CreateStorage(testAudit, row, nil)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func storageObject(st *store.Storage) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectStorage, ID: fmt.Sprint(st.ID), Name: st.Name}
}

// registeredNode is a node whose agent registered.
func (r *auditRig) registeredNode(t *testing.T) *store.Node {
	n, err := r.st.RegisterNode("gpu-registered", store.HashToken("gpu-registered"), "gpu-registered")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func auditNetworkBody(name string) string {
	return `{"name":"` + name + `","roles":["storage_sync"],"type":"host_ethernet","cidr":"172.25.0.0/24"}`
}

// network creates a network through the API and returns its id.
func (r *auditRig) network(t *testing.T, body string) string {
	rec := r.request(http.MethodPost, "/api/v1/networks", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	return createdID(rec)
}

// attachment attaches network id as att says and returns the attachment's id.
func (r *auditRig) attachment(t *testing.T, id string, att *store.NetworkAttachment) string {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	att.NetworkID = uint(n)
	if att.HCAs == "" {
		att.HCAs = "[]"
	}
	out, err := r.st.CreateNetworkAttachment(testAudit, att)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(out.ID)
}

func networkObject(id, name string) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectNetwork, ID: id, Name: name}
}

func (r *auditRig) model(t *testing.T, m *store.Model) *store.Model {
	out, err := r.st.UpsertModel(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func modelObject(m *store.Model) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectModel, ID: fmt.Sprint(m.ID), Name: m.Name}
}

// withoutModelMeta answers every model metadata read with nothing, so no
// request leaves the machine.
func withoutModelMeta(_ *testing.T, d *Deps) {
	d.FetchModelMeta = func(context.Context, string, string, string, string, []string) (*modelmeta.Meta, error) {
		return nil, errors.New("offline")
	}
}

// gpuNode is a registered node that reported one card, GPU-audit.
func (r *auditRig) gpuNode(t *testing.T) *store.Node {
	n := r.registeredNode(t)
	if err := r.st.UpdateNodeStatus(n.UUID, proto.NodeStatus{
		Sys:  proto.SysInfo{Hostname: n.Hostname, OS: "linux", Arch: "amd64", RuntimeDriver: "docker", GPUVendor: "nvidia"},
		GPUs: []proto.GPUInfo{{Index: 0, UUID: "GPU-audit", Name: "NVIDIA L20", Vendor: "nvidia", MemoryTotalBytes: 48 << 30, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// withAgentAnswer has every node RPC answered with answer.
func withAgentAnswer(answer string) func(*testing.T, *Deps) {
	return func(_ *testing.T, d *Deps) {
		d.CallNode = func(context.Context, string, string, any) (json.RawMessage, error) {
			return json.RawMessage(answer), nil
		}
	}
}

// userTemplate imports a user template model with the named specs and
// returns it as its events name it.
func (r *auditRig) userTemplate(t *testing.T, model string, specs ...string) store.AuditObject {
	batch := flatAPIFixture(model, specs[0])
	for _, spec := range specs[1:] {
		batch.Specs = append(batch.Specs, flatAPIFixture(model, spec).Specs[0])
	}
	if err := r.st.ImportUserInferenceCatalog(testAudit, []store.InferenceModel{batch}, true); err != nil {
		t.Fatal(err)
	}
	var row store.InferenceModel
	if err := r.st.DB().Where("model_id = ?", model).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	return store.AuditObject{Kind: store.AuditObjectInferenceTemplate, ID: fmt.Sprint(row.ID), Name: model}
}

// storeTelemetry saves the export setting as the app's service does,
// without an exporter.
type storeTelemetry struct {
	fakeTelemetry
	st *store.Store
}

func (s *storeTelemetry) UpdateExport(a store.Audit, u dto.TelemetryExportUpdate) (dto.TelemetryExport, error) {
	headers := make([]store.TelemetryHeader, 0, len(u.Headers))
	for _, h := range u.Headers {
		if h.Value != nil {
			headers = append(headers, store.TelemetryHeader{Name: h.Name, Value: *h.Value})
		}
	}
	return dto.TelemetryExport{}, s.st.SetTelemetryExportAudited(a, store.TelemetryExport{Enabled: u.Enabled, Endpoint: u.Endpoint, Headers: headers})
}

func withStoreTelemetry(_ *testing.T, d *Deps) { d.Telemetry = &storeTelemetry{st: d.Store} }

// withTestProviders serves the cloud accounts of the api-test-provider
// driver, which accepts any credentials and lists no instances.
func withTestProviders(t *testing.T, d *Deps) {
	provider.Register(apiProviderTestDriver{})
	box, err := auth.NewSecretbox("audit-providers")
	if err != nil {
		t.Fatal(err)
	}
	d.Providers = provider.NewService(d.Store, box)
}

// provider adds a cloud account named cloud and returns its id.
func (r *auditRig) provider(t *testing.T) string {
	p, err := r.deps.Providers.Add(context.Background(), testAudit, "api-test-provider", "cloud", provider.Credentials{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(p.ID)
}

// benchmark is a run in state measured from the server, created as an
// internal write.
func (r *auditRig) benchmark(t *testing.T, state string) *store.BenchmarkRun {
	run, err := r.st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(testAudit, &store.BenchmarkRun{Name: "bench", TargetKind: "external", BaseURL: "http://bench.example", LoadOrigin: "server", State: state}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func benchmarkObject(run *store.BenchmarkRun) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectBenchmark, ID: fmt.Sprint(run.ID), Name: run.Name}
}

// withBenchmarkGateway runs server benchmarks against a gateway that
// refuses every request permanently, so a run ends at once.
func withBenchmarkGateway(t *testing.T, d *Deps) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"refused","type":"invalid_request_error"}}`))
	}))
	t.Cleanup(gateway.Close)
	box, err := auth.NewSecretbox("audit-benchmark")
	if err != nil {
		t.Fatal(err)
	}
	d.AISecretbox = box
	d.Outside = OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}}
	d.Server = StaticServerSettings{Loopback: gateway.URL}
	// A server-origin run takes only a tokenizer the server keeps.
	d.Benchmarks.ArtifactDir = benchmarkArtifactDir(t)
}

// withAgentUpgrades runs the agent upgrade service over two online nodes on
// an old build, with the target build's binary at hand.
func withAgentUpgrades(t *testing.T, d *Deps) {
	tr := &upgradeAPITransport{connections: map[string]agentupgrade.Connection{}}
	for _, uuid := range []string{"upgrade-a", "upgrade-b"} {
		if _, err := d.Store.RegisterNode(uuid, store.HashToken(uuid), uuid); err != nil {
			t.Fatal(err)
		}
		if err := d.Store.SetNodeAgentInfo(uuid, "old-build", ""); err != nil {
			t.Fatal(err)
		}
		if err := d.Store.UpdateNodeStatus(uuid, proto.NodeStatus{Sys: proto.SysInfo{OS: "linux", Arch: "amd64"}}); err != nil {
			t.Fatal(err)
		}
		tr.connections[uuid] = agentupgrade.Connection{SessionID: "old-" + uuid, Version: "old-build", Caps: []string{proto.CapUpgradePush}, Ready: true}
	}
	svc, err := agentupgrade.New(d.Store, agentupgrade.Config{TargetVersion: "target-build", ArtifactDir: t.TempDir(), Transport: tr, Gateway: upgradeAPIGateway{},
		BinaryAvailable: func(name string) bool { return name == "gpuworks-agent-linux-amd64" },
		ReadBinary:      func(string) ([]byte, error) { return []byte("verified-build-fixture"), nil }})
	if err != nil {
		t.Fatal(err)
	}
	d.AgentUpgrades = AgentUpgradeHooks{Service: upgradeAPITestAdapter{service: svc}}
}

// agentUpgradeRequest previews an upgrade of every node and returns the
// request that starts it.
func (r *auditRig) agentUpgradeRequest(t *testing.T) string {
	rec := r.request(http.MethodPost, "/api/v1/agent-upgrades/preview", `{"scope":"all"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview = %d %s", rec.Code, rec.Body)
	}
	var p dto.AgentUpgradePreview
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(dto.AgentUpgradeCreateRequest{NodeUUIDs: p.NodeUUIDs, ExpectedTargetVersion: p.TargetVersion, ExpectedManifestFingerprint: p.ManifestFingerprint, IdempotencyKey: "audit-request"})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// agentUpgrade starts an upgrade batch through the API and returns its id.
func (r *auditRig) agentUpgrade(t *testing.T) string {
	rec := r.request(http.MethodPost, "/api/v1/agent-upgrades", r.agentUpgradeRequest(t))
	if rec.Code/100 != 2 {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	return createdID(rec)
}

// withLocalModelAgent answers the agent's inspection of a model directory
// with a complete Qwen2 directory, as the local registration tests do.
func withLocalModelAgent(t *testing.T, d *Deps) {
	report := modelmetadata.Report{Entries: []modelmetadata.Entry{{Path: ".", Format: "transformers"}}, ConfigRaw: `{"model_type":"qwen2","architectures":["Qwen2ForCausalLM"],"torch_dtype":"float16","max_position_embeddings":4096}`, README: "readme", Tasks: []string{"text-generation"}}
	d.CallNode = func(_ context.Context, _, method string, params any) (json.RawMessage, error) {
		if method != proto.RPCModelInspectDir {
			return nil, fmt.Errorf("unexpected rpc %s", method)
		}
		return inspectionAnswer(t, "/models/Qwen2", 99, report), nil
	}
}

// withURLModels lets the server read model directories on this machine.
func withURLModels(_ *testing.T, d *Deps) {
	d.Outside = OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}}
}

// withModelMeta answers every metadata read with an architecture.
func withModelMeta(_ *testing.T, d *Deps) {
	d.FetchModelMeta = func(context.Context, string, string, string, string, []string) (*modelmeta.Meta, error) {
		return &modelmeta.Meta{Arch: "Qwen3ForCausalLM", WeightBytes: 4096, ConfigRaw: `{"model_type":"qwen3"}`}, nil
	}
}

const auditTemplateYAML = `models:
- model_id: Acme/Flat
  display_title: Flat
  specs:
  - name: fp8-balanced
    display_name_zh_cn: Ada 及以上 · FP8
    display_name_en: Ada+ · FP8
    scenario: balanced
    engine: vllm
    image: vllm/vllm-openai:latest
    weights:
      quantization: fp8
      sources:
      - huggingface: Acme/Flat-FP8
    gpus: {vendor: nvidia, cc: ">=8.9"}
`

// templateObject is the stored template model as its events name it.
func (r *auditRig) templateObject(t *testing.T, model string) store.AuditObject {
	var row store.InferenceModel
	if err := r.st.DB().Where("model_id = ?", model).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	return store.AuditObject{Kind: store.AuditObjectInferenceTemplate, ID: fmt.Sprint(row.ID), Name: model}
}
