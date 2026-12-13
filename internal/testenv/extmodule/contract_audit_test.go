package extmodule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/accounts"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// auditEvents is every audit event, oldest first.
func auditEvents(t *testing.T, e *testenv.Env) []store.AuditEvent {
	t.Helper()
	var rows []store.AuditEvent
	if err := e.Store().DB().Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// The operations a connector reaches through Host.Accounts each append
// exactly one audit event with the account write, in the account's tenant,
// with the extension as the actor and the account as the object, and never
// the identity source's subject (ADR 0104 decisions 1 and 2). A write whose
// event cannot be appended does not happen.
//
//	go test -tags tenantguard ./internal/testenv/extmodule -run TestHostAccountOperationsAppendAuditEvents
func TestHostAccountOperationsAppendAuditEvents(t *testing.T) {
	m := newFakeIdentity("fakeid")
	e := identityEnv(t, m, nil)
	acc := m.accounts
	const subject = "corp:sentinel-5e1f"
	before := len(auditEvents(t, e))
	if _, err := acc.Upsert("acme", subject, accounts.Profile{Username: "erin"}); err != nil {
		t.Fatal(err)
	}
	// An operation that finds the account as asked changes nothing and
	// appends no event.
	ops := []struct {
		name string
		do   func() error
		want int
	}{
		{"rename", func() error { _, err := acc.Upsert("acme", subject, accounts.Profile{Username: "erin2"}); return err }, 1},
		{"display name", func() error {
			_, err := acc.Upsert("acme", subject, accounts.Profile{Username: "erin2", DisplayName: "Erin sentinel-5e1f"})
			return err
		}, 1},
		{"the same display name again", func() error {
			_, err := acc.Upsert("acme", subject, accounts.Profile{Username: "erin2", DisplayName: "Erin sentinel-5e1f"})
			return err
		}, 0},
		{"disable", func() error { return acc.Disable("acme", subject) }, 1},
		{"second disable", func() error { return acc.Disable("acme", subject) }, 0},
		{"enable", func() error { return acc.Enable("acme", subject) }, 1},
		{"second enable", func() error { return acc.Enable("acme", subject) }, 0},
		{"lock", func() error { return acc.Lock("acme", subject, nil, store.LockReasonPolicy) }, 1},
		{"the same lock again", func() error { return acc.Lock("acme", subject, nil, store.LockReasonPolicy) }, 0},
		{"unlock", func() error { return acc.Unlock("acme", subject) }, 1},
		{"second unlock", func() error { return acc.Unlock("acme", subject) }, 0},
		{"revoke sessions when there is none", func() error { _, err := acc.RevokeSessions("acme", subject); return err }, 0},
	}
	all := auditEvents(t, e)
	if len(all) != before+1 {
		t.Fatalf("creating an account appended %d events, want 1", len(all)-before)
	}
	for _, op := range ops {
		n := len(auditEvents(t, e))
		if err := op.do(); err != nil {
			t.Fatalf("%s: %v", op.name, err)
		}
		if got := len(auditEvents(t, e)) - n; got != op.want {
			t.Fatalf("%s appended %d events, want %d", op.name, got, op.want)
		}
	}
	recorded := auditEvents(t, e)[before:]
	erin, _, err := e.Store().LinkedAccount("acme", subject)
	if err != nil {
		t.Fatal(err)
	}
	// Signing in records the session's own event, not the connector's.
	if _, _, err := e.Store().CreateManagementSession(testAudit, erin, time.Hour, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	n := len(auditEvents(t, e))
	if ended, err := acc.RevokeSessions("acme", subject); err != nil || ended != 1 {
		t.Fatalf("revoke sessions: %d ended, %v", ended, err)
	}
	revoked := auditEvents(t, e)[n:]
	if len(revoked) != 1 {
		t.Fatalf("revoke sessions appended %d events, want 1", len(revoked))
	}
	recorded = append(recorded, revoked...)
	// A rename to the name it has (which Upsert checks first, so only a
	// race reaches the Store with it) records nothing either.
	n = len(auditEvents(t, e))
	if _, err := e.Store().RenameLinkedAccount(testAudit, "acme", subject, "erin2"); err != nil {
		t.Fatal(err)
	}
	if got := len(auditEvents(t, e)) - n; got != 0 {
		t.Fatalf("a rename to its own name appended %d events, want 0", got)
	}
	for _, ev := range recorded {
		if ev.ActorKind != store.AuditActorExtension || ev.ActorName != "fakeid" || ev.ActorUserID != nil || ev.Action != auth.ActionUsersManage.Name() ||
			deref(ev.ObjectKind) != store.AuditObjectUser || deref(ev.ObjectID) != fmt.Sprint(erin.ID) || ev.TenantID != erin.TenantID || ev.Result != store.AuditResultOK {
			t.Fatalf("event %+v", ev)
		}
		if strings.Contains(fmt.Sprintf("%+v %s %s", ev, deref(ev.ObjectID), deref(ev.ObjectName)), "sentinel-5e1f") {
			t.Fatalf("event %d records the subject", ev.ID)
		}
	}

	// The event's insert fails: the write it records does not happen.
	if err := e.Store().DB().Exec(`CREATE TRIGGER audit_fails BEFORE INSERT ON audit_events BEGIN SELECT RAISE(ABORT, 'injected'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if err := acc.Disable("acme", subject); err == nil {
		t.Fatal("a disable whose event failed succeeded")
	}
	if u, _, err := e.Store().LinkedAccount("acme", subject); err != nil || u.DisabledAt != nil {
		t.Fatalf("the account after the failed disable: %+v %v", u, err)
	}
	if _, err := acc.Upsert("acme", "corp:new", accounts.Profile{Username: "frank"}); err == nil {
		t.Fatal("a create whose event failed succeeded")
	}
	if _, _, err := e.Store().LinkedAccount("acme", "corp:new"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the account whose create failed exists: %v", err)
	}
}

// auditModule is a compiled module that writes its own table with an audit
// event of its own action, from a route of its own and from the background,
// and reads the audit events of the request it serves.
type auditModule struct {
	host *app.Host
}

func (m *auditModule) Name() string { return "acmeaudit" }

func (m *auditModule) Migrations() store.MigrationSet {
	return store.MigrationSet{Namespace: "acmeaudit", TablePrefix: "ee_acmeaudit_", Migrations: []store.Migration{{
		Version: 1, Name: "notes",
		Apply: func(tx *gorm.DB) error {
			return tx.Exec("CREATE TABLE ee_acmeaudit_notes (id INTEGER PRIMARY KEY, note TEXT NOT NULL)").Error
		},
	}}}
}

func (m *auditModule) Init(_ context.Context, h *app.Host) error {
	m.host = h
	h.MountAPI(auditRoutes{m})
	return nil
}

// write inserts note with the event of action on it.
func (m *auditModule) write(ctx context.Context, action, note string) error {
	return m.host.Tables().WriteAudited(m.host.Audit(ctx, action), store.AuditObject{Kind: store.AuditObjectSetting, ID: note}, func(tx *gorm.DB) error {
		return tx.Exec("INSERT INTO ee_acmeaudit_notes (note) VALUES (?)", note).Error
	})
}

func (m *auditModule) notes(t *testing.T, e *testenv.Env) int {
	t.Helper()
	var n int64
	if err := e.Store().DB().Raw("SELECT COUNT(*) FROM ee_acmeaudit_notes").Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	return int(n)
}

type auditRoutes struct{ m *auditModule }

func (auditRoutes) Name() string { return "acmeaudit" }

func (r auditRoutes) Routes(mt api.Mounter) {
	mt.Handle(api.RouteSpec{Method: http.MethodPost, Pattern: "/x/acmeaudit/notes", Access: api.AccessAdmin, Action: "acmeaudit.write", Community: true},
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			action := req.URL.Query().Get("action")
			if err := r.m.write(req.Context(), action, req.URL.Query().Get("note")); err != nil {
				var pe *messages.ProductError
				if errors.As(err, &pe) {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(pe.Code()))
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}))
	mt.Handle(api.RouteSpec{Method: http.MethodPost, Pattern: "/x/acmeaudit/nothing", Access: api.AccessAdmin, Action: "acmeaudit.nothing", Community: true},
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	mt.Handle(api.RouteSpec{Method: http.MethodGet, Pattern: "/x/acmeaudit/events", Access: api.AccessRead, Action: "acmeaudit.read", Community: true},
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			events, next, err := r.m.host.AuditEvents(req.Context(), store.AuditFilter{}, "", 0)
			if err != nil {
				var pe *messages.ProductError
				if errors.As(err, &pe) {
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(pe.Code()))
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"events": events, "next": next})
		}))
}

// A module's audited write commits its event with its row, on behalf of the
// module, with the caller as the actor and the request's address and id;
// an action that is not the module's own is refused with
// AUDIT_ACTION_NOT_OWNED and writes nothing; a write from the background is
// the module's own (actor kind extension). A route that appended nothing
// gets the core's route-level event; one that did gets nothing more.
func TestAModuleAppendsAuditEventsOfItsOwnActions(t *testing.T) {
	m := &auditModule{}
	e := testenv.NewWithExtensions(t, app.Extensions{Modules: []app.Module{m}}, nil)
	c := e.API(t)
	before := len(auditEvents(t, e))
	code, body := send(t, c, http.MethodPost, "/api/v1/x/acmeaudit/notes?action=acmeaudit.write&note=n1", "")
	if code != http.StatusNoContent {
		t.Fatalf("write = %d %s", code, body)
	}
	e.Store().FlushAuditQueue(context.Background())
	all := auditEvents(t, e)
	if len(all) != before+1 {
		t.Fatalf("%d events after an audited write, want 1 (no route-level event)", len(all)-before)
	}
	ev := all[before]
	if ev.Action != "acmeaudit.write" || ev.ActorKind != store.AuditActorSession || ev.ActorName != "admin" || deref(ev.OnBehalfOf) != "acmeaudit" ||
		deref(ev.ObjectID) != "n1" || deref(ev.RequestID) == "" || deref(ev.ClientAddr) == "" || deref(ev.CredentialRef) == "" {
		t.Fatalf("event %+v", ev)
	}
	for _, action := range []string{"deployments.delete", "other.write", "acmeaudit.", "acmeauditx.write"} {
		before = len(auditEvents(t, e))
		code, body := send(t, c, http.MethodPost, "/api/v1/x/acmeaudit/notes?action="+action+"&note=no", "")
		if code != http.StatusBadRequest || string(body) != messages.ErrorAuditActionNotOwned {
			t.Fatalf("%s = %d %s", action, code, body)
		}
		e.Store().FlushAuditQueue(context.Background())
		if got := auditEvents(t, e)[before:]; len(got) != 1 || got[0].Result != store.AuditResultRefused || got[0].Action != "acmeaudit.write" {
			t.Fatalf("after %s: events %+v, want only the core's refused one", action, got)
		}
	}
	if m.notes(t, e) != 1 {
		t.Fatalf("%d notes, want only the audited one", m.notes(t, e))
	}

	before = len(auditEvents(t, e))
	if code, _ := send(t, c, http.MethodPost, "/api/v1/x/acmeaudit/nothing", ""); code != http.StatusNoContent {
		t.Fatalf("nothing = %d", code)
	}
	e.Store().FlushAuditQueue(context.Background())
	if got := auditEvents(t, e)[before:]; len(got) != 1 || got[0].Action != "acmeaudit.nothing" || got[0].ObjectKind != nil || got[0].Result != store.AuditResultOK {
		t.Fatalf("a route that appended nothing: %+v", got)
	}

	before = len(auditEvents(t, e))
	if err := m.write(context.Background(), "acmeaudit.sweep", "bg"); err != nil {
		t.Fatal(err)
	}
	bg := auditEvents(t, e)[before]
	if bg.ActorKind != store.AuditActorExtension || bg.ActorName != "acmeaudit" || bg.TenantID != store.DefaultTenantID || bg.RequestID != nil || bg.ClientAddr != nil {
		t.Fatalf("background event %+v", bg)
	}

	// The event is the caller's tenant's, whatever object the module names
	// and whatever tenant it puts on it.
	caller := m.host.Audit(context.Background(), "acmeaudit.write")
	caller.Tenant = 2
	before = len(auditEvents(t, e))
	for _, obj := range []store.AuditObject{{Kind: store.AuditObjectSetting, ID: "x"}, {Kind: store.AuditObjectUser, ID: "1", Tenant: 3}, {}} {
		if err := m.host.Tables().WriteAudited(caller, obj, func(tx *gorm.DB) error {
			return tx.Exec("INSERT INTO ee_acmeaudit_notes (note) VALUES ('t2')").Error
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, ev := range auditEvents(t, e)[before:] {
		if ev.TenantID != 2 {
			t.Fatalf("a module event of a tenant-2 caller in tenant %d: %+v", ev.TenantID, ev)
		}
	}
}

// A module's read of the audit events is bound to the request it serves:
// an administrator's request reads the tenant's events without the chain's
// columns; a member's is refused with ACTION_NOT_ALLOWED; a read outside a
// request with HOST_READ_CALLER_REQUIRED. Another tenant's administrator
// reads a platform administrator's event in its tenant without the actor's
// name, address or credential (ADR 0104 decision 7, amended 2026-12-10). The cross-tenant read pages
// through the chain with its columns, in id order.
func TestAModuleReadsAuditEventsWithinTheRequest(t *testing.T) {
	m := &auditModule{}
	e := testenv.NewWithExtensions(t, app.Extensions{Modules: []app.Module{m}}, nil)
	c := e.API(t)
	if code, _ := send(t, c, http.MethodPost, "/api/v1/x/acmeaudit/notes?action=acmeaudit.write&note=n1", ""); code != http.StatusNoContent {
		t.Fatalf("write = %d", code)
	}
	resp, err := c.Get("/api/v1/x/acmeaudit/events")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), `"Hash"`) || strings.Contains(string(raw), `"PrevHash"`) || !strings.Contains(string(raw), "acmeaudit.write") {
		t.Fatalf("administrator's read = %d %s", resp.StatusCode, raw)
	}
	var out struct{ Next string }
	_ = json.Unmarshal(raw, &out)
	if strings.Contains(out.Next, "|") {
		t.Fatalf("cursor %q shows its contents", out.Next)
	}

	member := &store.User{TenantID: store.DefaultTenantID, Username: "erin", Role: "user"}
	if err := e.Store().DB().Create(member).Error; err != nil {
		t.Fatal(err)
	}
	ctx := auth.WithClaims(context.Background(), auth.Claims{UserID: member.ID, Username: "erin", Role: "user", TenantID: 1})
	if _, _, err := m.host.AuditEvents(ctx, store.AuditFilter{}, "", 0); !isProductCode(err, api.ErrorActionNotAllowed) {
		t.Fatalf("member's read = %v", err)
	}
	if _, _, err := m.host.AuditEvents(context.Background(), store.AuditFilter{}, "", 0); !isProductCode(err, messages.ErrorHostReadCallerRequired) {
		t.Fatalf("read outside a request = %v", err)
	}

	// A tenant's administrator reads an event a platform administrator
	// caused in the tenant with the actor named only as a platform
	// administrator, and the tenant's own actor in full, as the core's read
	// answers it.
	if err := e.Store().DB().Exec(`INSERT INTO tenants (id, slug, name, created_at) VALUES (2, 'acme', 'Acme', CURRENT_TIMESTAMP)`).Error; err != nil {
		t.Fatal(err)
	}
	dana := &store.User{TenantID: 2, Username: "dana", Role: "admin"}
	if err := e.Store().DB().Create(dana).Error; err != nil {
		t.Fatal(err)
	}
	for _, a := range []store.Audit{
		{Tenant: store.DefaultTenantID, ActorKind: store.AuditActorSession, ActorUserID: 1, ActorName: "admin", Action: "users.manage",
			RequestID: "rplatform-1", ClientAddr: "198.51.100.7", CredentialRef: "s:aaaaaaaaaaaa"},
		{Tenant: 2, ActorKind: store.AuditActorSession, ActorUserID: dana.ID, ActorName: "dana", Action: "users.manage",
			RequestID: "rtenant-1", ClientAddr: "203.0.113.4", CredentialRef: "s:bbbbbbbbbbbb"},
	} {
		if err := e.Store().AppendAudit(context.Background(), a, store.AuditObject{Kind: store.AuditObjectUser, ID: "8", Name: "erin", Tenant: 2}, store.AuditResultOK, ""); err != nil {
			t.Fatal(err)
		}
	}
	tenantCtx := auth.WithClaims(context.Background(), auth.Claims{UserID: dana.ID, Username: "dana", Role: "admin", TenantID: 2})
	recs, _, err := m.host.AuditEvents(tenantCtx, store.AuditFilter{}, "", 0)
	if err != nil {
		t.Fatalf("tenant administrator's read: %v", err)
	}
	byRequest := map[string]store.AuditRecord{}
	for _, rec := range recs {
		if rec.RequestID != nil {
			byRequest[*rec.RequestID] = rec
		}
	}
	if p, ok := byRequest["rplatform-1"]; !ok || !p.ActorPlatformAdministrator || p.ActorUserID != nil || p.ActorName != "" || p.ClientAddr != nil || p.CredentialRef != nil {
		t.Fatalf("the platform administrator's event reads %+v (found %t), want only a platform administrator", p, ok)
	}
	if o, ok := byRequest["rtenant-1"]; !ok || o.ActorPlatformAdministrator || o.ActorUserID == nil || *o.ActorUserID != dana.ID || o.ActorName != "dana" ||
		o.ClientAddr == nil || *o.ClientAddr != "203.0.113.4" || o.CredentialRef == nil || *o.CredentialRef != "s:bbbbbbbbbbbb" {
		t.Fatalf("the tenant's own event reads %+v (found %t), want the actor in full", o, ok)
	}
	// Filtering by the platform administrator's id finds nothing, as an id
	// nobody has; by the tenant's own account, its event.
	for _, id := range []uint{1, 999} {
		if recs, next, err := m.host.AuditEvents(tenantCtx, store.AuditFilter{ActorUserID: id}, "", 0); err != nil || len(recs) != 0 || next != "" {
			t.Fatalf("tenant read by actor %d: %d records, next %q, %v; want none", id, len(recs), next, err)
		}
	}
	if recs, _, err := m.host.AuditEvents(tenantCtx, store.AuditFilter{ActorUserID: dana.ID}, "", 0); err != nil || len(recs) != 1 || deref(recs[0].RequestID) != "rtenant-1" {
		t.Fatalf("tenant read by its own actor: %+v %v", recs, err)
	}

	chain, err := m.host.AuditEventsAcrossTenants(context.Background(), 0, 2)
	if err != nil || len(chain) != 2 || chain[0].ID != 1 || chain[1].ID != 2 || len(chain[1].PrevHash) != 32 {
		t.Fatalf("first page of the chain %+v %v", chain, err)
	}
	rest, err := m.host.AuditEventsAcrossTenants(context.Background(), chain[1].ID, 500)
	if err != nil || len(rest) == 0 || rest[0].ID != 3 || len(rest) > store.AuditPageMax {
		t.Fatalf("next page of the chain %d %v", len(rest), err)
	}
}

func isProductCode(err error, code string) bool {
	var pe *messages.ProductError
	return errors.As(err, &pe) && pe.Code() == code
}
