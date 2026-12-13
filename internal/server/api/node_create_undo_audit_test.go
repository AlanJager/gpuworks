package api

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// A node create whose node was made, with its ok event, and whose server
// address then could not be saved answers 500, takes the node back and
// records the request's failed event on the node in the same transaction:
// the request leaves exactly its ok event and its failed one, under one
// request id, and no node (ADR 0104 decision 3, amended 2026-12-10). The
// database refuses the address's update as a full disk would.
//
//	go test -tags tenantguard ./internal/server/api -run TestANodeCreateTakenBackRecordsItsFailure
func TestANodeCreateTakenBackRecordsItsFailure(t *testing.T) {
	for _, c := range []struct {
		name, column, body string
	}{
		{"the agent's server address", "server_url", `{"name":"gpu-new","server_url":"https://gw.example:8800"}`},
		{"the address the server dials", "server_dial_address", `{"name":"gpu-new","connect_mode":"server_dial","host_address":"192.0.2.20"}`},
	} {
		t.Run(c.column, func(t *testing.T) {
			rig := newAuditRig(t)
			const hook = "test:refuse_node_column"
			if err := rig.st.DB().Callback().Update().Before("gorm:update").Register(hook, func(db *gorm.DB) {
				if dest, ok := db.Statement.Dest.(map[string]any); ok && db.Statement.Table == "nodes" {
					if _, ok := dest[c.column]; ok {
						_ = db.AddError(errors.New("database or disk is full"))
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = rig.st.DB().Callback().Update().Remove(hook) })
			action := writeRoutesWithAction(t)["POST /api/v1/nodes"]

			rec := rig.request(http.MethodPost, "/api/v1/nodes", c.body)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("%s refused: %d %s, want 500", c.name, rec.Code, rec.Body)
			}
			rig.st.FlushAuditQueue(context.Background())
			got := rig.events()[rig.before:]
			if len(got) != 2 {
				t.Fatalf("%d events, want the create's ok and its failure: %+v", len(got), got)
			}
			ok, failed := got[0], got[1]
			if ok.Result != store.AuditResultOK || failed.Result != store.AuditResultFailed || deref(failed.Code) != "INTERNAL_ERROR" {
				t.Fatalf("events %s then %s %q, want ok then failed INTERNAL_ERROR", ok.Result, failed.Result, deref(failed.Code))
			}
			for _, ev := range got {
				if ev.Action != action || deref(ev.ObjectKind) != store.AuditObjectNode || deref(ev.ObjectID) != deref(ok.ObjectID) ||
					deref(ev.ObjectName) != "gpu-new" || deref(ev.RequestID) == "" || deref(ev.RequestID) != deref(ok.RequestID) {
					t.Fatalf("event %+v, want the request's %s on its node", ev, action)
				}
			}
			if _, err := rig.st.NodeByUUID(deref(ok.ObjectID)); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("the node is still there: %v", err)
			}
		})
	}
}
