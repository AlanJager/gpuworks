package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// A tenant's administrator reads an event a platform administrator caused
// in the tenant with the actor named only as a platform administrator: no
// user id or name, no client address, no credential; the tenant's own
// actors keep every field, and a filter by the platform administrator's id
// finds nothing. The list and the export answer alike. The
// platform administrator's list and export name the actor in full, and the
// chain verifies over the stored rows, which keep every column (ADR 0104
// decision 7, amended 2026-12-10).
//
//	go test -tags tenantguard ./internal/server/api -run TestATenantReadsAPlatformAdministratorAsSuch
func TestATenantReadsAPlatformAdministratorAsSuch(t *testing.T) {
	rig := newAuditReadRig(t)
	ctx := context.Background()
	platform := store.Audit{Tenant: store.DefaultTenantID, ActorKind: store.AuditActorSession, ActorUserID: 1, ActorName: "admin",
		Action: "users.manage", RequestID: "rplatform-1", ClientAddr: "198.51.100.7", CredentialRef: "s:aaaaaaaaaaaa"}
	own := store.Audit{Tenant: 2, ActorKind: store.AuditActorSession, ActorUserID: rig.tenantAdmin.UserID, ActorName: "dana",
		Action: "users.manage", RequestID: "rtenant-1", ClientAddr: "203.0.113.4", CredentialRef: "s:bbbbbbbbbbbb"}
	for _, a := range []store.Audit{platform, own} {
		obj := store.AuditObject{Kind: store.AuditObjectUser, ID: "8", Name: "erin", Tenant: 2}
		if err := rig.st.AppendAudit(ctx, a, obj, store.AuditResultOK, ""); err != nil {
			t.Fatal(err)
		}
	}
	type wire struct {
		ActorKind     string  `json:"actor_kind"`
		ActorUserID   *uint   `json:"actor_user_id"`
		ActorName     string  `json:"actor_name"`
		Platform      bool    `json:"actor_platform_administrator"`
		RequestID     *string `json:"request_id"`
		ClientAddr    *string `json:"client_addr"`
		CredentialRef *string `json:"credential_ref"`
	}
	byRequest := func(name string, items []wire) map[string]wire {
		t.Helper()
		out := map[string]wire{}
		for _, it := range items {
			if it.RequestID != nil {
				out[*it.RequestID] = it
			}
		}
		if _, ok := out["rplatform-1"]; !ok {
			t.Fatalf("%s: no event of the platform request in %+v", name, items)
		}
		if _, ok := out["rtenant-1"]; !ok {
			t.Fatalf("%s: no event of the tenant request in %+v", name, items)
		}
		return out
	}
	export := func(name string, via func() *bytes.Buffer) []wire {
		t.Helper()
		var out []wire
		sc := bufio.NewScanner(via())
		for sc.Scan() {
			var w wire
			if err := json.Unmarshal(sc.Bytes(), &w); err != nil {
				t.Fatalf("%s: %v: %s", name, err, sc.Bytes())
			}
			out = append(out, w)
		}
		return out
	}
	hidden := func(name string, w wire) {
		t.Helper()
		if !w.Platform || w.ActorUserID != nil || w.ActorName != "" || w.ClientAddr != nil || w.CredentialRef != nil || w.ActorKind != store.AuditActorSession {
			t.Fatalf("%s: the platform administrator's event reads %+v, want only a platform administrator", name, w)
		}
	}
	shown := func(name string, w wire, a store.Audit) {
		t.Helper()
		if w.Platform || w.ActorUserID == nil || *w.ActorUserID != a.ActorUserID || w.ActorName != a.ActorName ||
			deref(w.ClientAddr) != a.ClientAddr || deref(w.CredentialRef) != a.CredentialRef {
			t.Fatalf("%s: event reads %+v, want the actor %s in full", name, w, a.ActorName)
		}
	}

	rec := rig.as(rig.tenantAdmin, http.MethodGet, "/api/v1/audit-events", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("tenant list = %d %s", rec.Code, rec.Body)
	}
	list := byRequest("tenant list", decodeList[struct{ Items []wire }](t, rec.Body.Bytes()).Items)
	hidden("tenant list", list["rplatform-1"])
	shown("tenant list", list["rtenant-1"], own)

	// Filtering by the platform administrator's id answers what an id
	// nobody has answers, so the filter cannot name the hidden actor; the
	// tenant's own accounts filter as before.
	for _, id := range []uint{platform.ActorUserID, 999} {
		rec := rig.as(rig.tenantAdmin, http.MethodGet, fmt.Sprintf("/api/v1/audit-events?actor_user_id=%d", id), "")
		if rec.Code != http.StatusOK || rec.Body.String() != `{"items":[],"next":null}`+"\n" {
			t.Fatalf("tenant list by actor %d = %d %q, want no events", id, rec.Code, rec.Body)
		}
	}
	rec = rig.as(rig.tenantAdmin, http.MethodGet, fmt.Sprintf("/api/v1/audit-events?actor_user_id=%d", own.ActorUserID), "")
	if items := decodeList[struct{ Items []wire }](t, rec.Body.Bytes()).Items; rec.Code != http.StatusOK || len(items) != 1 || deref(items[0].RequestID) != "rtenant-1" {
		t.Fatalf("tenant list by its own actor = %d %s", rec.Code, rec.Body)
	}

	tenantExport := byRequest("tenant export", export("tenant export", func() *bytes.Buffer {
		rec := rig.as(rig.tenantAdmin, http.MethodGet, "/api/v1/audit-events/export", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("tenant export = %d %s", rec.Code, rec.Body)
		}
		return rec.Body
	}))
	hidden("tenant export", tenantExport["rplatform-1"])
	shown("tenant export", tenantExport["rtenant-1"], own)

	rec = rig.do(rig.session, http.MethodGet, "/api/v1/audit-events?tenant_id=2", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("platform list = %d %s", rec.Code, rec.Body)
	}
	full := byRequest("platform list", decodeList[struct{ Items []wire }](t, rec.Body.Bytes()).Items)
	shown("platform list", full["rplatform-1"], platform)
	shown("platform list", full["rtenant-1"], own)

	chain := byRequest("platform export", export("platform export", func() *bytes.Buffer {
		rec := rig.do(rig.session, http.MethodGet, "/api/v1/audit-events/export", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("platform export = %d %s", rec.Code, rec.Body)
		}
		return rec.Body
	}))
	shown("platform export", chain["rplatform-1"], platform)

	// The rows keep every column: the chain verifies over them.
	check, err := rig.st.VerifyAuditChain(ctx, nil, 0)
	if err != nil || check.Broken != nil || !check.Done {
		t.Fatalf("verify = %+v, %v", check, err)
	}
	var stored store.AuditEvent
	if err := rig.st.DB().Where("request_id = ?", "rplatform-1").First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if deref(stored.ClientAddr) != platform.ClientAddr || deref(stored.CredentialRef) != platform.CredentialRef || stored.ActorName != platform.ActorName {
		t.Fatalf("stored row %+v, want every column as recorded", stored)
	}
}
