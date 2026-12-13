package api

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// auditReadRig is a router with events in two tenants: three in the
// default tenant, two in tenant 2. Accounts of tenant 2 cannot sign in yet
// (a session's account is read in the default tenant until ADR 0094 step
// 3), so its administrator and member call the handlers through the route's
// action check with the identity managementAuth would have resolved.
type auditReadRig struct {
	*auditRig
	tenantAdmin, tenantMember auth.Claims
}

func newAuditReadRig(t *testing.T) *auditReadRig {
	t.Helper()
	rig := newAuditRig(t)
	if err := rig.st.DB().Exec(`INSERT INTO tenants (id, slug, name, created_at) VALUES (2, 'acme', 'Acme', CURRENT_TIMESTAMP)`).Error; err != nil {
		t.Fatal(err)
	}
	mk := func(name, role string) auth.Claims {
		u := &store.User{TenantID: 2, Username: name, Role: role}
		if err := rig.st.DB().Create(u).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := rig.st.InTenant(2).DisableUser(testAudit, u.ID); err != nil {
			t.Fatal(err)
		}
		return auth.Claims{UserID: u.ID, Username: name, Role: role, TenantID: 2, SessionID: "tenant-session-" + name}
	}
	out := &auditReadRig{auditRig: rig, tenantAdmin: mk("dana", "admin"), tenantMember: mk("erin", "user")}
	for i := 0; i < 3; i++ {
		u := rig.member(fmt.Sprintf("m%d", i))
		if _, err := rig.st.DisableUser(testAudit, u.ID); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// as sends a request as claims through the handler of the audit route
// method path, behind the route's action check.
func (r *auditReadRig) as(claims auth.Claims, method, path, body string) *httptest.ResponseRecorder {
	r.t.Helper()
	a := &apiHandlers{d: r.deps}
	route, _, _ := strings.Cut(path, "?")
	var h http.HandlerFunc
	switch method + " " + route {
	case "GET /api/v1/audit-events":
		h = a.listAuditEvents
	case "GET /api/v1/audit-events/export":
		h = a.exportAuditEvents
	case "POST /api/v1/audit-events/verify":
		h = a.verifyAuditChain
	default:
		r.t.Fatalf("no audit route %s %s", method, route)
	}
	act, _ := coreRouteAction(method, route)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = withIdentity(req, identity{claims: claims})
	rec := httptest.NewRecorder()
	actionGuard(act, h).ServeHTTP(rec, req)
	return rec
}

// countByTenant is how many events each tenant holds.
func (r *auditReadRig) countByTenant() map[store.TenantID]int {
	out := map[store.TenantID]int{}
	for _, ev := range r.events() {
		out[ev.TenantID]++
	}
	return out
}

func decodeList[T any](t *testing.T, body []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return out
}

// The list is scoped by caller: a platform administrator reads every
// tenant (each event with its tenant and peer), or one with tenant_id; a
// tenant's administrator reads the tenant's events without the tenant, the
// peer or any chain column; a member is refused, an anonymous caller too.
func TestAuditEventsListScopesByCaller(t *testing.T) {
	rig := newAuditReadRig(t)
	rec := rig.do(rig.session, http.MethodGet, "/api/v1/audit-events", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("platform list = %d %s", rec.Code, rec.Body)
	}
	raw := decodeList[struct {
		Items []map[string]json.RawMessage `json:"items"`
		Next  json.RawMessage              `json:"next"`
	}](t, rec.Body.Bytes())
	inTenant := rig.countByTenant()
	if len(raw.Items) != inTenant[1]+inTenant[2] || inTenant[2] != 2 || string(raw.Next) != "null" {
		t.Fatalf("platform list holds %d events (stored %v), next %s", len(raw.Items), inTenant, raw.Next)
	}
	wantKeys := "action,actor_kind,actor_name,actor_platform_administrator,actor_user_id,at,client_addr,code,credential_ref,object_id,object_kind,object_name,on_behalf_of,peer_addr,request_id,result,tenant_id"
	if got := auditJSONKeys(raw.Items[0]); got != wantKeys {
		t.Fatalf("platform keys %s\nwant %s", got, wantKeys)
	}
	tenants := map[string]int{}
	for _, it := range raw.Items {
		tenants[string(it["tenant_id"])]++
	}
	if tenants["1"] != inTenant[1] || tenants["2"] != 2 {
		t.Fatalf("tenants %v", tenants)
	}
	rec = rig.do(rig.session, http.MethodGet, "/api/v1/audit-events?tenant_id=2", "")
	if got := decodeList[struct{ Items []map[string]json.RawMessage }](t, rec.Body.Bytes()); rec.Code != http.StatusOK || len(got.Items) != 2 {
		t.Fatalf("platform list of tenant 2 = %d %s", rec.Code, rec.Body)
	}

	rec = rig.as(rig.tenantAdmin, http.MethodGet, "/api/v1/audit-events", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("tenant list = %d %s", rec.Code, rec.Body)
	}
	tenantList := decodeList[struct{ Items []map[string]json.RawMessage }](t, rec.Body.Bytes())
	if len(tenantList.Items) != 2 {
		t.Fatalf("tenant administrator reads %d events, want the tenant's 2", len(tenantList.Items))
	}
	wantTenantKeys := "action,actor_kind,actor_name,actor_platform_administrator,actor_user_id,at,client_addr,code,credential_ref,object_id,object_kind,object_name,on_behalf_of,request_id,result"
	if got := auditJSONKeys(tenantList.Items[0]); got != wantTenantKeys {
		t.Fatalf("tenant keys %s\nwant %s", got, wantTenantKeys)
	}
	for _, it := range tenantList.Items {
		if string(it["object_name"]) != `"dana"` && string(it["object_name"]) != `"erin"` {
			t.Fatalf("a tenant administrator read another tenant's event: %v", it)
		}
	}
	for _, q := range []string{"tenant_id=1", "client_addr=192.0.2.1", "credential_ref=s:0"} {
		rec := rig.as(rig.tenantAdmin, http.MethodGet, "/api/v1/audit-events?"+q, "")
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"FIELD_INVALID"`) {
			t.Errorf("tenant administrator with %s = %d %s", q, rec.Code, rec.Body)
		}
	}
	if rec := rig.as(rig.tenantMember, http.MethodGet, "/api/v1/audit-events", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("member = %d %s", rec.Code, rec.Body)
	}
	if rec := rig.do("", http.MethodGet, "/api/v1/audit-events", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d", rec.Code)
	}
	if rec := rig.do(rig.session, http.MethodDelete, "/api/v1/audit-events", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE = %d", rec.Code)
	}
}

// One event in the literal wire form a tenant's read answers.
func TestAuditEventWireForm(t *testing.T) {
	user := uint(7)
	ev := store.AuditEvent{ID: 9, At: 1_796_000_000_123, TenantID: 2, ActorKind: "session", ActorUserID: &user, ActorName: "dana",
		Action: "users.manage", ObjectKind: ptr("user"), ObjectID: ptr("8"), ObjectName: ptr("erin"), Result: "refused",
		Code: ptr("ACTION_NOT_ALLOWED"), RequestID: ptr("r0a1b2c3d-4"), ClientAddr: ptr("203.0.113.9"), PeerAddr: ptr("192.0.2.10"),
		CredentialRef: ptr("s:0123456789ab"), HashVersion: 1, PrevHash: make([]byte, 32), Hash: make([]byte, 32)}
	got, _ := json.Marshal(auditEventDTO(ev.Record()))
	want := `{"at":"2026-11-30T00:53:20.123Z","actor_kind":"session","actor_user_id":7,"actor_name":"dana","actor_platform_administrator":false,"on_behalf_of":null,` +
		`"action":"users.manage","object_kind":"user","object_id":"8","object_name":"erin","result":"refused","code":"ACTION_NOT_ALLOWED",` +
		`"request_id":"r0a1b2c3d-4","client_addr":"203.0.113.9","credential_ref":"s:0123456789ab"}`
	if string(got) != want {
		t.Fatalf("tenant wire\n got %s\nwant %s", got, want)
	}
	got, _ = json.Marshal(platformAuditEventDTO(ev))
	want = strings.TrimSuffix(want, "}") + `,"tenant_id":2,"peer_addr":"192.0.2.10"}`
	if string(got) != want {
		t.Fatalf("platform wire\n got %s\nwant %s", got, want)
	}
	var back map[string]any
	if err := json.Unmarshal(got, &back); err != nil || back["peer_addr"] != "192.0.2.10" || back["tenant_id"] != float64(2) {
		t.Fatalf("round trip %v %v", back, err)
	}
}

func ptr(s string) *string { return &s }

// auditJSONKeys is m's keys, sorted and joined.
func auditJSONKeys(m map[string]json.RawMessage) string {
	return strings.Join(auditSortedKeys(m), ",")
}

// Pages go newest first, a limit at a time; the cursor is opaque (it holds
// no id in clear) and belongs to the scope it was read in.
func TestAuditEventsPagesWithAnOpaqueCursor(t *testing.T) {
	rig := newAuditReadRig(t)
	var seen []string
	cursor := ""
	for i := 0; ; i++ {
		path := "/api/v1/audit-events?limit=2"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		rec := rig.do(rig.session, http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("page %d = %d %s", i, rec.Code, rec.Body)
		}
		page := decodeList[struct {
			Items []struct {
				At string `json:"at"`
			}
			Next *string `json:"next"`
		}](t, rec.Body.Bytes())
		for _, it := range page.Items {
			seen = append(seen, it.At)
		}
		if page.Next == nil {
			break
		}
		cursor = *page.Next
		if strings.ContainsAny(cursor, "|") {
			t.Fatalf("cursor %q is not opaque", cursor)
		}
		if i > 4 {
			t.Fatal("paging never ended")
		}
	}
	if n := rig.countByTenant(); len(seen) != n[1]+n[2] {
		t.Fatalf("%d events over the pages, want %d", len(seen), n[1]+n[2])
	}
	for i := 1; i < len(seen); i++ {
		a, errA := time.Parse(time.RFC3339Nano, seen[i-1])
		b, errB := time.Parse(time.RFC3339Nano, seen[i])
		if errA != nil || errB != nil || b.After(a) {
			t.Fatalf("not newest first: %v", seen)
		}
	}
	rec := rig.do(rig.session, http.MethodGet, "/api/v1/audit-events?limit=1", "")
	next := *decodeList[struct{ Next *string }](t, rec.Body.Bytes()).Next
	// A platform cursor is not a tenant's.
	if rec := rig.as(rig.tenantAdmin, http.MethodGet, "/api/v1/audit-events?cursor="+url.QueryEscape(next), ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("a platform cursor in a tenant's read = %d %s", rec.Code, rec.Body)
	}
	for _, q := range []string{"limit=0", "limit=201", "cursor=xyz", "from=yesterday", "result=maybe", "object_id=3", "actor_user_id=-1",
		"from=2026-01-02T00:00:00Z&to=2026-01-01T00:00:00Z", "action=users.manage"} {
		if rec := rig.do(rig.session, http.MethodGet, "/api/v1/audit-events?"+q, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s", q, rec.Code, rec.Body)
		}
	}
	// Filtering by action across tenants needs a tenant; with one it works.
	if rec := rig.do(rig.session, http.MethodGet, "/api/v1/audit-events?action=users.manage&tenant_id=2", ""); rec.Code != http.StatusOK ||
		len(decodeList[struct{ Items []any }](t, rec.Body.Bytes()).Items) != 2 {
		t.Fatalf("action filter = %d %s", rec.Code, rec.Body)
	}
}

// The verification is a platform administrator's: a tenant's administrator
// is refused. It answers what it checked and the head, continues after its
// cursor, reports a break as a finding (200), and each call appends an
// audit.verify event.
func TestAuditVerifyRoute(t *testing.T) {
	rig := newAuditReadRig(t)
	if rec := rig.as(rig.tenantAdmin, http.MethodPost, "/api/v1/audit-events/verify", `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("tenant administrator = %d %s", rec.Code, rec.Body)
	}
	if rec := rig.do("", http.MethodPost, "/api/v1/audit-events/verify", `{}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d", rec.Code)
	}
	if rec := rig.do(rig.session, http.MethodGet, "/api/v1/audit-events/verify", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", rec.Code)
	}
	for _, body := range []string{`{"limit":-1}`, `{"limit":100001}`, `{"cursor":{"id":1,"hash":"zz"}}`, `{"extra":1}`} {
		if rec := rig.do(rig.session, http.MethodPost, "/api/v1/audit-events/verify", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s", body, rec.Code, rec.Body)
		}
	}
	type result struct {
		Checked int64
		Last    *struct {
			ID   uint64 `json:"id"`
			Hash string `json:"hash"`
		}
		Done   bool
		Broken *struct {
			Code   string         `json:"code"`
			Params map[string]any `json:"params"`
		}
		OldestAt *string `json:"oldest_at"`
	}
	rig.flushed()
	before := len(rig.events())
	rec := rig.do(rig.session, http.MethodPost, "/api/v1/audit-events/verify", `{"limit":3}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("verify = %d %s", rec.Code, rec.Body)
	}
	first := decodeList[result](t, rec.Body.Bytes())
	if first.Checked != 3 || first.Done || first.Last == nil || first.Last.ID != 3 || first.OldestAt == nil {
		t.Fatalf("first part %s", rec.Body)
	}
	all := rig.events()
	if len(all) != before+1 || all[before].Action != "audit.verify" || all[before].Result != store.AuditResultOK || deref(all[before].ObjectID) != "1" {
		t.Fatalf("verify event %+v", all[before:])
	}
	body, _ := json.Marshal(map[string]any{"cursor": first.Last})
	rec = rig.do(rig.session, http.MethodPost, "/api/v1/audit-events/verify", string(body))
	rest := decodeList[result](t, rec.Body.Bytes())
	if rec.Code != http.StatusOK || !rest.Done || rest.Broken != nil || rest.Checked < 5 {
		t.Fatalf("rest %d %s", rec.Code, rec.Body)
	}
	if err := rig.st.DB().Exec(`UPDATE audit_events SET actor_name = 'x' WHERE id = 2`).Error; err != nil {
		t.Fatal(err)
	}
	rec = rig.do(rig.session, http.MethodPost, "/api/v1/audit-events/verify", `{}`)
	broken := decodeList[result](t, rec.Body.Bytes())
	if rec.Code != http.StatusOK || broken.Broken == nil || broken.Broken.Code != "AUDIT_CHAIN_BROKEN" || broken.Broken.Params["id"] != float64(2) {
		t.Fatalf("broken %d %s", rec.Code, rec.Body)
	}
	all = rig.events()
	if last := all[len(all)-1]; last.Action != "audit.verify" || last.Result != store.AuditResultFailed || deref(last.Code) != "AUDIT_CHAIN_BROKEN" {
		t.Fatalf("broken verify event %+v", last)
	}
}

// A platform administrator's export is a run of consecutive ids with every
// column, which a verifier written here from the published encoding (not
// the store's) accepts; two exports, the first's to the second's from, meet
// without a gap. A tenant's export holds only the tenant's events and no
// chain column. Each export appends an audit.read event.
func TestAuditExportVerifiesIndependently(t *testing.T) {
	rig := newAuditReadRig(t)
	rig.flushed()
	export := func(caller any, query string) (int, []map[string]any) {
		var rec *httptest.ResponseRecorder
		switch c := caller.(type) {
		case string:
			rec = rig.do(c, http.MethodGet, "/api/v1/audit-events/export"+query, "")
		case auth.Claims:
			rec = rig.as(c, http.MethodGet, "/api/v1/audit-events/export"+query, "")
		}
		if ct := rec.Header().Get("Content-Type"); rec.Code == http.StatusOK && ct != "application/x-ndjson" {
			t.Fatalf("content type %q", ct)
		}
		var lines []map[string]any
		sc := bufio.NewScanner(bytes.NewReader(rec.Body.Bytes()))
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("line %q: %v", sc.Text(), err)
			}
			lines = append(lines, m)
		}
		return rec.Code, lines
	}
	code, all := export(rig.session, "")
	if code != http.StatusOK || len(all) < 5 {
		t.Fatalf("export = %d with %d lines", code, len(all))
	}
	if err := verifyExport(all, nil); err != nil {
		t.Fatalf("independent verifier: %v", err)
	}
	// Split at the third row's time: the halves meet.
	cut := time.UnixMilli(int64(all[2]["at_ms"].(float64))).UTC().Format(time.RFC3339Nano)
	_, first := export(rig.session, "?to="+url.QueryEscape(cut))
	_, second := export(rig.session, "?from="+url.QueryEscape(cut))
	if len(first) == 0 || len(second) == 0 || first[len(first)-1]["hash"] != second[0]["prev_hash"] {
		t.Fatalf("the two exports do not meet: %d and %d lines", len(first), len(second))
	}
	if err := verifyExport(second, first[len(first)-1]); err != nil {
		t.Fatalf("second export: %v", err)
	}

	before := len(rig.events())
	code, tenantLines := export(rig.tenantAdmin, "")
	if code != http.StatusOK || len(tenantLines) != 2 {
		t.Fatalf("tenant export = %d with %d lines", code, len(tenantLines))
	}
	for _, l := range tenantLines {
		for _, k := range []string{"id", "hash", "prev_hash", "hash_version", "tenant_id", "peer_addr"} {
			if _, ok := l[k]; ok {
				t.Fatalf("a tenant's export carries %s: %v", k, l)
			}
		}
	}
	after := rig.events()
	if len(after) != before+1 || after[before].Action != "audit.read" || after[before].ActorName != "dana" || after[before].TenantID != 2 {
		t.Fatalf("export event %+v", after[before:])
	}
	if code, _ := export(rig.tenantMember, ""); code != http.StatusForbidden {
		t.Fatalf("member export = %d", code)
	}
	if code, _ := export(rig.session, "?from=nope"); code != http.StatusBadRequest {
		t.Fatalf("bad from = %d", code)
	}
	assertNoSentinel(t, rig.events())
}

// verifyExport checks lines as an outside tool would, from the encoding as
// docs/reference/audit-events.md publishes it: version byte, then id, at
// and tenant_id as 8-byte big-endian integers, the texts with a 4-byte
// length, a presence byte before each nullable column, anchor_hash raw.
// prev, when given, is the line before the first.
func verifyExport(lines []map[string]any, prev map[string]any) error {
	var expect []byte
	if prev != nil {
		expect, _ = hex.DecodeString(prev["hash"].(string))
	}
	var lastID float64
	for i, l := range lines {
		id := l["id"].(float64)
		if i > 0 && id != lastID+1 {
			return fmt.Errorf("ids %v then %v: not consecutive", lastID, id)
		}
		lastID = id
		prevHash, _ := hex.DecodeString(l["prev_hash"].(string))
		if expect != nil && !bytes.Equal(prevHash, expect) {
			return fmt.Errorf("line %d does not link", i)
		}
		if i == 0 && prev == nil && id == 1 && !bytes.Equal(prevHash, make([]byte, 32)) {
			return fmt.Errorf("the first row does not start from zero")
		}
		var b []byte
		b = append(b, byte(l["hash_version"].(float64)))
		u64 := func(v float64) { b = binary.BigEndian.AppendUint64(b, uint64(int64(v))) }
		text := func(s string) { b = binary.BigEndian.AppendUint32(b, uint32(len(s))); b = append(b, s...) }
		null := func(k string) {
			v, ok := l[k].(string)
			if !ok {
				b = append(b, 0)
				return
			}
			b = append(b, 1)
			text(v)
		}
		u64(id)
		u64(l["at_ms"].(float64))
		u64(l["tenant_id"].(float64))
		text(l["actor_kind"].(string))
		if v, ok := l["actor_user_id"].(float64); ok {
			b = append(b, 1)
			u64(v)
		} else {
			b = append(b, 0)
		}
		text(l["actor_name"].(string))
		null("on_behalf_of")
		text(l["action"].(string))
		for _, k := range []string{"object_kind", "object_id", "object_name"} {
			null(k)
		}
		text(l["result"].(string))
		for _, k := range []string{"code", "request_id", "client_addr", "peer_addr", "credential_ref"} {
			null(k)
		}
		if v, ok := l["anchor_hash"].(string); ok {
			raw, _ := hex.DecodeString(v)
			b = append(append(b, 1), raw...)
		} else {
			b = append(b, 0)
		}
		sum := sha256.Sum256(append(append([]byte{}, prevHash...), b...))
		if hex.EncodeToString(sum[:]) != l["hash"].(string) {
			return fmt.Errorf("line %d (id %v) does not hash to its hash", i, id)
		}
		expect = sum[:]
	}
	return nil
}
