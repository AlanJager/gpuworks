package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenant|TestALimitedPlatform.*Tenant' ./internal/server/api/

// tenantsRig is a router over a file store with the default tenant's
// administrator, a member of the default tenant, and a second tenant
// ("second", id 2) with its own administrator; the tenant capacity, the
// server's limit and the data files' tenancy raise are the test's.
type tenantsRig struct {
	st                   *store.Store
	router               http.Handler
	admin, member, other *http.Cookie
	limiter              *switchLimiter
	capacity             *store.TenantLimit
	raised               []int
	raiseErr             error
}

func newTenantsRig(t *testing.T) *tenantsRig {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "tenants.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("tenants-test-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.CreateTenant(context.Background(), store.NewTenant{Slug: "second", Name: "Second",
		Admin: &store.NewTenantAdmin{Username: "boss", Password: "second-boss-password-2026"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rig := &tenantsRig{st: st, limiter: newSwitchLimiter(featuregate.Full)}
	rig.router = Router(Deps{Store: st, Bus: st.Bus, AuthSigner: signer, Server: &raisingServer{rig: rig},
		Extensions: ExtensionDeps{Platform: rig.limiter, TenantCapacity: func() *store.TenantLimit { return rig.capacity }}})
	admin, err := st.UserByID(1)
	if err != nil {
		t.Fatal(err)
	}
	rig.admin = sessionCookie(t, st, admin)
	rig.member = sessionCookie(t, st, createAccount(t, st, store.DefaultTenantID, "member", "user"))
	rig.other = sessionCookie(t, st, second.Admin)
	return rig
}

// raisingServer records the data file raises in its rig, or fails them
// with the rig's error.
type raisingServer struct {
	StaticServerSettings
	rig *tenantsRig
}

func (s *raisingServer) RaiseDataFileTenancy(version int) error {
	if s.rig.raiseErr != nil {
		return s.rig.raiseErr
	}
	s.rig.raised = append(s.rig.raised, version)
	return nil
}

func (rig *tenantsRig) do(method, path string, cookie *http.Cookie, body string) (int, string) {
	rec := tenantRequest(rig.router, method, path, cookie, body)
	return rec.Code, createdAtRE.ReplaceAllString(rec.Body.String(), `"created_at":"T"`)
}

// createdAtRE stands for every tenant's creation time, which the server
// sets.
var createdAtRE = regexp.MustCompile(`"created_at":"[^"]+"`)

func (rig *tenantsRig) tenants(t *testing.T) int64 {
	t.Helper()
	n, err := rig.st.CountTenants(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

const (
	defaultTenantJSON = `{"id":1,"slug":"default","name":"Default","state":"enabled","created_at":"T","sign_in_path":"/login","actions":{"can_rename":true,"can_disable":false,"can_enable":false}}`
	secondTenantJSON  = `{"id":2,"slug":"second","name":"Second","state":"enabled","created_at":"T","sign_in_path":"/t/second/login","actions":{"can_rename":true,"can_disable":false,"can_enable":false}}`
	acmeTenantJSON    = `{"id":3,"slug":"acme","name":"Acme","state":"enabled","created_at":"T","sign_in_path":"/t/acme/login","actions":{"can_rename":true,"can_disable":false,"can_enable":false}}`
)

// A platform administrator lists the tenants, the default tenant first, all
// of them or a page; creates one (201, without and with its first
// administrator, raising this server's data files' tenancy records before
// answering); reads one; and renames one. Everything else about the wire is
// literal: missing ids, methods the routes do not take, and filters the
// list does not take.
func TestTenantRoutesWireJSON(t *testing.T) {
	rig := newTenantsRig(t)
	want := func(method, path, body string, status int, wantBody string) {
		t.Helper()
		code, got := rig.do(method, path, rig.admin, body)
		if code != status || got != wantBody+"\n" {
			t.Fatalf("%s %s = %d %s, want %d %s", method, path, code, got, status, wantBody)
		}
	}
	created := `{"items":[` + defaultTenantJSON + `,` + secondTenantJSON + `],"total":2,"actions":{"can_create":true},"create_refusal":null}`
	want(http.MethodGet, "/api/v1/tenants", "", http.StatusOK, created)

	want(http.MethodPost, "/api/v1/tenants", `{"slug":"acme","name":" Acme "}`, http.StatusCreated,
		acmeTenantJSON[:len(acmeTenantJSON)-1]+`,"admin":null}`)
	if len(rig.raised) != 1 || rig.raised[0] != store.TenancyMarkerVersion {
		t.Fatalf("the data files' tenancy records were raised %v, want once to %d", rig.raised, store.TenancyMarkerVersion)
	}

	code, body := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin,
		`{"slug":"beta","name":"Beta","admin":{"username":"chief","password":"beta-chief-password-2026","display_name":"Chief"}}`)
	if code != http.StatusCreated {
		t.Fatalf("creating beta with its administrator = %d %s", code, body)
	}
	var withAdmin struct {
		ID    uint64         `json:"id"`
		Admin map[string]any `json:"admin"`
	}
	if err := json.Unmarshal([]byte(body), &withAdmin); err != nil {
		t.Fatal(err)
	}
	if withAdmin.ID != 4 || withAdmin.Admin["username"] != "chief" || withAdmin.Admin["role"] != auth.RoleAdmin ||
		withAdmin.Admin["display_name"] != "Chief" || len(withAdmin.Admin) != 14 {
		t.Fatalf("beta and its administrator = %s", body)
	}
	assertNoSecret(t, body)
	if u, err := rig.st.InTenant(4).AuthenticateUser("chief", "beta-chief-password-2026"); err != nil || u.Role != auth.RoleAdmin {
		t.Fatalf("chief signing in to beta = %+v, %v", u, err)
	}

	want(http.MethodGet, "/api/v1/tenants?page=2&page_size=2", "", http.StatusOK,
		`{"items":[`+acmeTenantJSON+`,{"id":4,"slug":"beta","name":"Beta","state":"enabled","created_at":"T","sign_in_path":"/t/beta/login","actions":{"can_rename":true,"can_disable":false,"can_enable":false}}],"page":2,"page_size":2,"total":4,"actions":{"can_create":true},"create_refusal":null}`)
	want(http.MethodGet, "/api/v1/tenants/3", "", http.StatusOK, acmeTenantJSON)
	want(http.MethodPatch, "/api/v1/tenants/3", `{"name":"Acme Labs"}`, http.StatusOK,
		`{"id":3,"slug":"acme","name":"Acme Labs","state":"enabled","created_at":"T","sign_in_path":"/t/acme/login","actions":{"can_rename":true,"can_disable":false,"can_enable":false}}`)

	for name, c := range map[string]struct {
		method, path, body string
		status             int
		want               string
	}{
		"a missing tenant":       {http.MethodGet, "/api/v1/tenants/99", "", http.StatusNotFound, `{"code":"TENANT_NOT_FOUND","error":"no tenant has this id","params":{"tenant_id":99}}`},
		"an id that is no id":    {http.MethodGet, "/api/v1/tenants/acme", "", http.StatusNotFound, `{"code":"TENANT_NOT_FOUND","error":"no resource has this id"}`},
		"renaming a missing one": {http.MethodPatch, "/api/v1/tenants/99", `{"name":"Nobody"}`, http.StatusNotFound, `{"code":"TENANT_NOT_FOUND","error":"no tenant has this id","params":{"tenant_id":99}}`},
		"a rename without a name": {http.MethodPatch, "/api/v1/tenants/3", `{}`, http.StatusBadRequest,
			`{"code":"TENANT_NAME_INVALID","error":"name is required: 1 to 128 characters without control characters","params":{"max":128}}`},
		"a blank rename": {http.MethodPatch, "/api/v1/tenants/3", `{"name":"  "}`, http.StatusBadRequest,
			`{"code":"TENANT_NAME_INVALID","error":"name is required: 1 to 128 characters without control characters","params":{"max":128}}`},
		"a filtered list": {http.MethodGet, "/api/v1/tenants?q=acme", "", http.StatusBadRequest, ""},
		"a bad page":      {http.MethodGet, "/api/v1/tenants?page=0", "", http.StatusBadRequest, ""},
		"deleting":        {http.MethodDelete, "/api/v1/tenants/3", "", http.StatusMethodNotAllowed, ""},
		"replacing":       {http.MethodPut, "/api/v1/tenants", "", http.StatusMethodNotAllowed, ""},
	} {
		code, got := rig.do(c.method, c.path, rig.admin, c.body)
		if code != c.status || c.want != "" && got != c.want+"\n" {
			t.Errorf("%s: %s %s = %d %s, want %d %s", name, c.method, c.path, code, got, c.status, c.want)
		}
	}
	if n := rig.tenants(t); n != 4 {
		t.Fatalf("%d tenants after the refusals, want 4", n)
	}
}

// What a creation is refused with, in the order the rules are checked, and
// that a refused creation creates nothing, not even its administrator, and
// raises no data file.
func TestTenantCreationRefusesBadInputAndCreatesNothing(t *testing.T) {
	rig := newTenantsRig(t)
	const slugInvalid = `{"code":"TENANT_SLUG_INVALID","error":"a slug is 2 to 32 characters of a-z, 0-9 and -, starting with a letter and not ending with -","params":{"max":32,"min":2}}`
	const nameInvalid = `{"code":"TENANT_NAME_INVALID","error":"name is required: 1 to 128 characters without control characters","params":{"max":128}}`
	for name, c := range map[string]struct {
		body   string
		status int
		want   string
	}{
		"no slug":             {`{"name":"Acme"}`, http.StatusBadRequest, slugInvalid},
		"an upper-case slug":  {`{"slug":"Acme","name":"Acme"}`, http.StatusBadRequest, slugInvalid},
		"a slug ending in -":  {`{"slug":"acme-","name":"Acme"}`, http.StatusBadRequest, slugInvalid},
		"a one-letter slug":   {`{"slug":"a","name":"Acme"}`, http.StatusBadRequest, slugInvalid},
		"a slug that is long": {`{"slug":"a23456789012345678901234567890123","name":"Acme"}`, http.StatusBadRequest, slugInvalid},
		"no name":             {`{"slug":"acme"}`, http.StatusBadRequest, nameInvalid},
		"a control character": {`{"slug":"acme","name":"Ac\u0007me"}`, http.StatusBadRequest, nameInvalid},
		"the default slug": {`{"slug":"default","name":"Again"}`, http.StatusConflict,
			`{"code":"TENANT_SLUG_TAKEN","error":"another tenant has this slug","params":{"slug":"default"}}`},
		"a taken slug": {`{"slug":"second","name":"Again"}`, http.StatusConflict,
			`{"code":"TENANT_SLUG_TAKEN","error":"another tenant has this slug","params":{"slug":"second"}}`},
		"an administrator without a username": {`{"slug":"acme","name":"Acme","admin":{"password":"acme-chief-password-2026"}}`, http.StatusBadRequest,
			`{"code":"USERNAME_INVALID","error":"username must be 1 to 64 characters of plain text without surrounding white space","params":{"max":64}}`},
		"an administrator's bad display name": {`{"slug":"acme","name":"Acme","admin":{"username":"chief","display_name":"a\u0000b"}}`, http.StatusBadRequest,
			`{"code":"DISPLAY_NAME_INVALID","error":"display_name is required: text of at most 128 characters without control characters, \"\" to clear it","params":{"max":128}}`},
		"an unknown field": {`{"slug":"acme","name":"Acme","plan":"gold"}`, http.StatusBadRequest, ""},
	} {
		code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, c.body)
		if code != c.status || c.want != "" && got != c.want+"\n" {
			t.Errorf("%s: %d %s, want %d %s", name, code, got, c.status, c.want)
		}
	}
	code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"acme","name":"Acme","admin":{"username":"chief","password":"short"}}`)
	var refusal struct{ Code string }
	if code != http.StatusBadRequest || json.Unmarshal([]byte(got), &refusal) != nil || refusal.Code == "" {
		t.Fatalf("an administrator's weak password = %d %s", code, got)
	}
	if n := rig.tenants(t); n != 2 || len(rig.raised) != 0 {
		t.Fatalf("after the refusals: %d tenants, data files raised %v; want 2 and none", n, rig.raised)
	}
}

// Only a platform administrator reaches the routes: a member of the
// default tenant lacks the level, another tenant's administrator is outside
// the action's platform scope, and an anonymous caller is not signed in.
func TestTenantRoutesAreAPlatformAdministratorsOnly(t *testing.T) {
	rig := newTenantsRig(t)
	for _, r := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/tenants", ""},
		{http.MethodPost, "/api/v1/tenants", `{"slug":"acme","name":"Acme"}`},
		{http.MethodGet, "/api/v1/tenants/2", ""},
		{http.MethodPatch, "/api/v1/tenants/2", `{"name":"Taken over"}`},
	} {
		for _, c := range []struct {
			who    string
			cookie *http.Cookie
			status int
			want   string
		}{
			{"a member", rig.member, http.StatusForbidden, `{"code":"ADMINISTRATOR_REQUIRED","error":"administrator role required"}`},
			{"another tenant's administrator", rig.other, http.StatusForbidden,
				`{"code":"ACTION_NOT_ALLOWED","error":"this action is not allowed to the caller","params":{"action":"tenants.manage"}}`},
			{"an anonymous caller", &http.Cookie{Name: "unrelated", Value: "x"}, http.StatusUnauthorized, ""},
		} {
			code, got := rig.do(r.method, r.path, c.cookie, r.body)
			if code != c.status || c.want != "" && got != c.want+"\n" {
				t.Errorf("%s: %s %s = %d %s, want %d %s", c.who, r.method, r.path, code, got, c.status, c.want)
			}
		}
	}
	if n := rig.tenants(t); n != 2 {
		t.Fatalf("%d tenants, want 2", n)
	}
	if read, err := rig.st.TenantByID(context.Background(), 2); err != nil || read.Name != "Second" {
		t.Fatalf("the second tenant reads %+v, %v", read, err)
	}
}

// A creation past the tenant capacity is refused 409 with the capacity's
// own notice, and the list says so before anyone submits: can_create false
// and the same notice. Lowering the capacity under the tenants there are
// touches none of them; without a capacity there is no limit.
func TestTenantCreationIsJudgedAgainstTheTenantCapacity(t *testing.T) {
	rig := newTenantsRig(t)
	full := messages.NewProductError("ACME_TENANTS_FULL", "this server holds at most 3 tenants", map[string]any{"max": 3})
	rig.capacity = &store.TenantLimit{Max: 3, Refuse: full}
	if code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"acme","name":"Acme"}`); code != http.StatusCreated {
		t.Fatalf("the third tenant = %d %s", code, got)
	}
	const refused = `{"code":"ACME_TENANTS_FULL","error":"this server holds at most 3 tenants","params":{"max":3}}`
	code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"beta","name":"Beta","admin":{"username":"chief"}}`)
	if code != http.StatusConflict || got != refused+"\n" {
		t.Fatalf("the fourth tenant = %d %s, want 409 %s", code, got, refused)
	}
	code, got = rig.do(http.MethodGet, "/api/v1/tenants?page=1&page_size=1", rig.admin, "")
	const listState = `"actions":{"can_create":false},"create_refusal":{"code":"ACME_TENANTS_FULL","params":{"max":3},"message":"this server holds at most 3 tenants"}}`
	if code != http.StatusOK || got != `{"items":[`+defaultTenantJSON+`],"page":1,"page_size":1,"total":3,`+listState+"\n" {
		t.Fatalf("the list at the capacity = %d %s", code, got)
	}

	rig.capacity = &store.TenantLimit{Max: 1, Refuse: full}
	if n := rig.tenants(t); n != 3 {
		t.Fatalf("a lower capacity left %d tenants, want 3", n)
	}
	if code, got := rig.do(http.MethodGet, "/api/v1/tenants/3", rig.admin, ""); code != http.StatusOK {
		t.Fatalf("a tenant above a lowered capacity reads %d %s", code, got)
	}
	rig.capacity = nil
	if code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"beta","name":"Beta"}`); code != http.StatusCreated {
		t.Fatalf("without a capacity = %d %s", code, got)
	}
}

// Under a read-only or locked server, creating and renaming a tenant are
// changes and are refused before the handler, and the list's create
// refusal is that refusal; a limit that refuses only growth serves both,
// since a tenant holds nothing (ADR 0136 decision 11.5).
func TestALimitedPlatformRefusesTenantChanges(t *testing.T) {
	rig := newTenantsRig(t)
	for _, c := range []struct {
		access featuregate.Access
		code   string
		text   string
	}{
		{featuregate.ReadOnly, messages.ErrorPlatformReadOnly, "this server is read-only; what runs keeps running and can be viewed, changes are refused"},
		{featuregate.Locked, messages.ErrorPlatformLocked, "this server is locked; it can be viewed, and changes and inference are refused until it is unlocked"},
	} {
		rig.limiter.set(PlatformLimit{Access: c.access})
		for _, r := range []struct{ method, path, body string }{
			{http.MethodPost, "/api/v1/tenants", `{"slug":"acme","name":"Acme"}`},
			{http.MethodPatch, "/api/v1/tenants/2", `{"name":"Renamed"}`},
		} {
			code, got := rig.do(r.method, r.path, rig.admin, r.body)
			if code != http.StatusForbidden || got != `{"code":"`+c.code+`","error":"`+c.text+`"}`+"\n" {
				t.Errorf("%s under %v = %d %s", r.method, c.access, code, got)
			}
		}
		// The rename the limit refuses is not offered either.
		frozen := func(tenant string) string {
			return strings.Replace(tenant, `"can_rename":true`, `"can_rename":false`, 1)
		}
		code, got := rig.do(http.MethodGet, "/api/v1/tenants/2", rig.admin, "")
		if code != http.StatusOK || got != frozen(secondTenantJSON)+"\n" {
			t.Fatalf("reading a tenant under %v = %d %s", c.access, code, got)
		}
		code, got = rig.do(http.MethodGet, "/api/v1/tenants?page=1&page_size=1", rig.admin, "")
		want := `{"items":[` + frozen(defaultTenantJSON) + `],"page":1,"page_size":1,"total":2,"actions":{"can_create":false},"create_refusal":{"code":"` + c.code + `","message":"` + c.text + `"}}` + "\n"
		if code != http.StatusOK || got != want {
			t.Fatalf("the list under %v = %d %s, want %s", c.access, code, got, want)
		}
	}
	rig.limiter.set(PlatformLimit{Access: featuregate.Full, Growth: messages.NewProductError("ACME_GROWTH_HELD", "no growth", nil)})
	if code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"acme","name":"Acme"}`); code != http.StatusCreated {
		t.Fatalf("a growth limit refused creating a tenant: %d %s", code, got)
	}
	if code, got := rig.do(http.MethodPatch, "/api/v1/tenants/3", rig.admin, `{"name":"Acme Labs"}`); code != http.StatusOK {
		t.Fatalf("a growth limit refused a rename: %d %s", code, got)
	}
	if code, got := rig.do(http.MethodGet, "/api/v1/tenants?page=1&page_size=1", rig.admin, ""); code != http.StatusOK ||
		got != `{"items":[`+defaultTenantJSON+`],"page":1,"page_size":1,"total":3,"actions":{"can_create":true},"create_refusal":null}`+"\n" {
		t.Fatalf("the list under a growth limit = %d %s", code, got)
	}
}

// When this server's data files cannot be raised after the tenant was
// created, the creation answers 500 with the cause: the tenant exists, and
// the next serve open raises the records from the database's marker.
func TestTenantCreationReportsAFailedDataFileRaise(t *testing.T) {
	rig := newTenantsRig(t)
	rig.raiseErr = errors.New("injected tenancy record failure")
	code, got := rig.do(http.MethodPost, "/api/v1/tenants", rig.admin, `{"slug":"acme","name":"Acme"}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("a failed raise = %d %s, want 500", code, got)
	}
	if n := rig.tenants(t); n != 3 {
		t.Fatalf("%d tenants, want the created one kept", n)
	}
}
