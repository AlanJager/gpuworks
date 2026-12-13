package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The answers of provision.SSHInstaller.UninstallAgent (uninstall.go), as
// the node deletion sees them: nil once the agent is verified gone; the
// uninstall command's stderr and exit, wrapped; the verification finding
// the agent still there; and a connection that never opened.
var (
	uninstallCommandFailed = fmt.Errorf("uninstall agent: %s: %w", "permission denied", errors.New("Process exited with status 9"))
	uninstallLeftAgent     = errors.New("agent service or process remains after uninstall")
	uninstallUnreachable   = &provision.SSHConnectionError{Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}}
)

// A node deletion whose SSH uninstall ran is recorded as failed when it
// answers 409 afterwards, whether the uninstall was not confirmed or the
// deletion was refused once the agent was gone (a deployment named the node
// after the preview): the effect ran on the host, so it is not a refusal
// (ADR 0104 decision 3). A refusal before the uninstall (no saved SSH
// credentials) stays refused, and a confirmed uninstall followed by the
// deletion records the node's ok event in the deletion's transaction. The
// failed and refused events go through the queue, so nothing is committed
// before it flushes.
//
//	go test -tags tenantguard ./internal/server/api -run TestANodeDeletionAfterItsUninstallRanIsFailed
func TestANodeDeletionAfterItsUninstallRanIsFailed(t *testing.T) {
	var uninstall func(*store.Node) error
	var target *store.Node
	rig := newAuditRig(t, func(d *Deps) {
		d.NodeInstaller = nodeUninstallerStub{uninstall: func(context.Context, provision.SSHProbeRequest) error {
			return uninstall(target)
		}}
	})
	action := writeRoutesWithAction(t)["DELETE /api/v1/nodes/{uuid}"]
	withSSH := func(name string) *store.Node {
		t.Helper()
		n, _, err := rig.st.CreateNodePending(name, "agent_dial")
		if err != nil {
			t.Fatal(err)
		}
		if err := rig.st.SetNodeServerURL(n.UUID, "https://control.example"); err != nil {
			t.Fatal(err)
		}
		if _, err := rig.st.SetNodeSSHCredential(n.UUID, "gpu.example", 22, "ubuntu", store.NodeSSHSecrets{Password: "x"}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// one deletes n, flushes the queue and answers the response's code and
	// the one event the request left.
	one := func(name string, n *store.Node, wantStatus int) (string, store.AuditEvent) {
		t.Helper()
		target = n
		rec := rig.request(http.MethodDelete, "/api/v1/nodes/"+n.UUID, "")
		if rec.Code != wantStatus {
			t.Fatalf("%s: status %d %s, want %d", name, rec.Code, rec.Body, wantStatus)
		}
		var body struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if wantStatus != http.StatusOK {
			if committed := rig.events()[rig.before:]; len(committed) != 0 {
				t.Fatalf("%s: %d events committed before the queue flushed: %+v", name, len(committed), committed)
			}
		}
		rig.st.FlushAuditQueue(context.Background())
		got := rig.events()[rig.before:]
		if len(got) != 1 {
			t.Fatalf("%s: %d events, want one: %+v", name, len(got), got)
		}
		if got[0].Action != action || deref(got[0].ObjectID) != n.UUID {
			t.Fatalf("%s: event %s on %q, want %s on %s", name, got[0].Action, deref(got[0].ObjectID), action, n.UUID)
		}
		return body.Code, got[0]
	}
	kept := func(name string, n *store.Node) {
		t.Helper()
		if _, err := rig.st.NodeByUUID(n.UUID); err != nil {
			t.Fatalf("%s: the node is gone: %v", name, err)
		}
	}

	for _, c := range []struct {
		name string
		err  error
	}{
		{"the uninstall command fails", uninstallCommandFailed},
		{"the agent remains after the uninstall", uninstallLeftAgent},
		{"the host cannot be reached", uninstallUnreachable},
	} {
		n := withSSH("unconfirmed")
		uninstall = func(*store.Node) error { return c.err }
		code, ev := one(c.name, n, http.StatusConflict)
		if code != ErrorNodeUninstallUnconfirmed || ev.Result != store.AuditResultFailed || deref(ev.Code) != ErrorNodeUninstallUnconfirmed {
			t.Fatalf("%s: answered %s, recorded %s %q; want failed %s", c.name, code, ev.Result, deref(ev.Code), ErrorNodeUninstallUnconfirmed)
		}
		kept(c.name, n)
	}

	// The uninstall succeeds, and a deployment names the node before the
	// deletion's transaction reads it: the deletion is refused with the
	// agent gone.
	n := withSSH("named-after-preview")
	uninstall = func(n *store.Node) error {
		_, err := createDeployment(rig.st, &store.Deployment{Name: "late", ServedName: "late", State: "active", NodeID: n.ID, NodeIDs: fmt.Sprintf("[%d]", n.ID), NNodes: 1, Replicas: 1})
		return err
	}
	code, ev := one("refused after the uninstall", n, http.StatusConflict)
	if code != messages.ErrorNodeInUse || ev.Result != store.AuditResultFailed || deref(ev.Code) != messages.ErrorNodeInUse {
		t.Fatalf("refused after the uninstall: answered %s, recorded %s %q; want failed %s", code, ev.Result, deref(ev.Code), messages.ErrorNodeInUse)
	}
	kept("refused after the uninstall", n)

	// No SSH credentials: refused before anything runs on the host.
	bare := rig.node(t)
	uninstall = func(*store.Node) error {
		t.Error("uninstall ran for a node without SSH credentials")
		return nil
	}
	code, ev = one("no SSH credentials", bare, http.StatusConflict)
	if code != ErrorNodeDeleteSSHRequired || ev.Result != store.AuditResultRefused || deref(ev.Code) != ErrorNodeDeleteSSHRequired {
		t.Fatalf("no SSH credentials: answered %s, recorded %s %q; want refused %s", code, ev.Result, deref(ev.Code), ErrorNodeDeleteSSHRequired)
	}

	// A confirmed uninstall and a deletion: the node's ok event.
	n = withSSH("removed")
	uninstall = func(*store.Node) error { return nil }
	_, ev = one("deleted", n, http.StatusOK)
	if ev.Result != store.AuditResultOK || deref(ev.ObjectKind) != store.AuditObjectNode {
		t.Fatalf("deleted: recorded %s on %q, want ok on the node", ev.Result, deref(ev.ObjectKind))
	}
	if _, err := rig.st.NodeByUUID(n.UUID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted: the node is still there: %v", err)
	}
}
