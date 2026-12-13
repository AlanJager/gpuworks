package store

import (
	"errors"
	"slices"
	"testing"

	"gorm.io/gorm"
)

// Run with the tag that compiles the dynamic check in, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestNodeSetDeletionRecords' ./internal/server/store/

// nodesUsedByTwoTenants makes three registered nodes in a new store: a
// stopped deployment of the default tenant on the first, and one of tenant
// 2 that spans the other two.
func nodesUsedByTwoTenants(t *testing.T) (st *Store, nodes []*Node, mine, theirs *Deployment) {
	t.Helper()
	st = newTestStore(t)
	second := secondTenant(t, st)
	dora, _, err := st.InTenant(DefaultTenantID).CreateExternalUser(testAudit, "dora", "acme", "corp:1")
	if err != nil {
		t.Fatal(err)
	}
	carol, _, err := second.CreateExternalUser(testAudit, "carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gpu-a", "gpu-b", "gpu-c"} {
		n, err := st.RegisterNode(name, HashToken(name), name)
		if err != nil {
			t.Fatal(err)
		}
		nodes = append(nodes, n)
	}
	mine = &Deployment{OwnerAccountID: dora.ID, Name: "mine", ServedName: "mine", State: DeployStopped,
		NodeID: nodes[0].ID, NodeIDs: jsonUintList(nodes[0].ID)}
	theirs = &Deployment{TenantID: 2, OwnerAccountID: carol.ID, Name: "theirs", ServedName: "theirs", State: DeployStopped,
		NodeID: nodes[1].ID, NodeIDs: jsonUintList(nodes[1].ID, nodes[2].ID)}
	for _, dep := range []*Deployment{mine, theirs} {
		if _, err := st.CreateDeployment(dep); err != nil {
			t.Fatal(err)
		}
	}
	return st, nodes, mine, theirs
}

// A management deletion of a set of nodes records, in its own transaction,
// one event for each node it deleted and one for each deployment that went
// with them, once however many of the nodes it used, each in its own
// tenant; a node it did not find records nothing. The events cost one read
// of the chain's head and one insert per tenant (1 + T statements, each
// tenant having fewer than 50 of them) beyond the same deletion
// unrecorded, not a statement per event.
func TestNodeSetDeletionRecordsEachDeletedResourceInItsTenant(t *testing.T) {
	deleteSet := func(st *Store, a *Audit, nodes []*Node) []NodeDeleteResult {
		results, err := st.deleteNodes(a, []string{nodes[0].UUID, nodes[1].UUID, "no-such-node", nodes[2].UUID},
			nodeDeleteOptions{withIdleDeployments: true, by: platformAdmin})
		if err != nil {
			t.Fatal(err)
		}
		return results
	}
	// The same deletion with no Audit, as the internal paths run it, in a
	// store of its own.
	var unrecorded int64
	t.Run("unrecorded", func(t *testing.T) {
		plainStore, plainNodes, _, _ := nodesUsedByTwoTenants(t)
		plainCount := countStatements(t, plainStore)
		deleteSet(plainStore, nil, plainNodes)
		unrecorded = plainCount()
	})

	st, nodes, mine, theirs := nodesUsedByTwoTenants(t)
	before := len(storedAudit(t, st))
	a := testAudit
	a.Mark = NewAuditMark()
	count := countStatements(t, st)
	results := deleteSet(st, &a, nodes)
	recorded := count()
	if err := st.settleAudit(a, nil); err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		wantErr := error(nil)
		if r.UUID == "no-such-node" {
			wantErr = ErrNotFound
		}
		if !errors.Is(r.Err, wantErr) {
			t.Fatalf("node %s: %v, want %v", r.UUID, r.Err, wantErr)
		}
	}
	assertDeploymentsGone(t, st, mine, theirs)

	events := storedAudit(t, st)[before:]
	type recordedEvent struct {
		tenant   TenantID
		kind, id string
	}
	var got []recordedEvent
	for _, ev := range events {
		got = append(got, recordedEvent{ev.TenantID, deref(ev.ObjectKind), deref(ev.ObjectID)})
		if ev.Action != a.Action || ev.Result != AuditResultOK {
			t.Fatalf("event %+v, want the deletion's ok event", ev)
		}
	}
	want := []recordedEvent{
		{DefaultTenantID, AuditObjectNode, nodes[0].UUID},
		{DefaultTenantID, AuditObjectNode, nodes[1].UUID},
		{DefaultTenantID, AuditObjectNode, nodes[2].UUID},
		{DefaultTenantID, AuditObjectDeployment, AuditObjectID(mine.ID)},
		{2, AuditObjectDeployment, AuditObjectID(theirs.ID)},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("events = %+v, want %+v", got, want)
	}
	if n := a.Mark.Committed(); n != len(want) {
		t.Fatalf("the request counts %d committed events, want %d", n, len(want))
	}
	// One read of the chain's head and one insert for each of the two
	// tenants: 3 statements for the 5 events.
	t.Logf("the deletion ran %d statements unrecorded and %d recorded", unrecorded, recorded)
	if extra := recorded - unrecorded; extra != 3 {
		t.Fatalf("recording %d events ran %d more statements (%d against %d), want 1 + 2 tenants = 3", len(want), extra, recorded, unrecorded)
	}
	if v := verifyAll(t, st); v.Broken != nil {
		t.Fatalf("verify %+v", v)
	}
}

// A refused node deletion records no event and is no unchanged write: the
// refusal is the request's to record (ADR 0104 decision 3).
func TestNodeSetDeletionRecordsNothingWhenRefused(t *testing.T) {
	st := newTestStore(t)
	node, err := st.RegisterNode("shared-node", HashToken("shared"), "shared-node")
	if err != nil {
		t.Fatal(err)
	}
	referencedByTwoTenants(t, st, func(d *Deployment) { d.NodeID, d.NodeIDs = node.ID, jsonUintList(node.ID) })
	before := len(storedAudit(t, st))
	a := testAudit
	a.Mark = NewAuditMark()
	if _, err := st.DeleteNodeAndDeployments(a, node.UUID, true, defaultTenantMember); !errors.Is(err, ErrReferenced) {
		t.Fatalf("a member's deletion = %v, want the refusal", err)
	}
	if after := len(storedAudit(t, st)); after != before {
		t.Fatalf("a refused deletion appended %d events", after-before)
	}
	if a.Mark.Committed() != 0 || a.Mark.Unchanged() {
		t.Fatalf("mark committed %d, unchanged %v; want neither", a.Mark.Committed(), a.Mark.Unchanged())
	}
}

// errDiskFull is the failure the second tenant's insert is given.
var errDiskFull = errors.New("database or disk is full")

// When the insert of the second tenant's events fails, after the first
// tenant's went in, the deletion rolls back whole: every node, model and
// deployment stays, no event is stored, and the request counts none. The
// database refuses the insert of tenant 2's rows as a full disk would.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestACascadeDeletionRollsBackWhenTheSecondTenantsInsertFails' ./internal/server/store/
func TestACascadeDeletionRollsBackWhenTheSecondTenantsInsertFails(t *testing.T) {
	refuseTenantTwo := func(t *testing.T, st *Store) {
		t.Helper()
		const hook = "test:refuse_tenant_two_audit_insert"
		if err := st.DB().Callback().Create().Before("gorm:create").Register(hook, func(db *gorm.DB) {
			if db.Statement.Table != "audit_events" {
				return
			}
			if rows, ok := db.Statement.Dest.([]*AuditEvent); ok && len(rows) > 0 && rows[0].TenantID == 2 {
				_ = db.AddError(errDiskFull)
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.DB().Callback().Create().Remove(hook) })
	}
	kept := func(t *testing.T, st *Store, before int, a Audit, err error) {
		t.Helper()
		if !errors.Is(err, errDiskFull) {
			t.Fatalf("deletion = %v, want the insert's failure", err)
		}
		if after := len(storedAudit(t, st)); after != before {
			t.Fatalf("%d events stored after the rollback", after-before)
		}
		if a.Mark.Committed() != 0 {
			t.Fatalf("the request counts %d committed events", a.Mark.Committed())
		}
	}

	t.Run("nodes", func(t *testing.T) {
		st, nodes, mine, theirs := nodesUsedByTwoTenants(t)
		refuseTenantTwo(t, st)
		before := len(storedAudit(t, st))
		a := testAudit
		a.Mark = NewAuditMark()
		_, err := st.deleteNodes(&a, []string{nodes[0].UUID, nodes[1].UUID, nodes[2].UUID},
			nodeDeleteOptions{withIdleDeployments: true, by: platformAdmin})
		err = st.settleAudit(a, err)
		kept(t, st, before, a, err)
		for _, n := range nodes {
			if _, err := st.NodeByUUID(n.UUID); err != nil {
				t.Fatalf("node %s: %v, want it kept", n.Name, err)
			}
		}
		assertDeploymentsKept(t, st, mine, theirs)
	})
	t.Run("models", func(t *testing.T) {
		st := newTestStore(t)
		model, err := st.UpsertModel(&Model{Source: "modelscope", SourceID: "Qwen/Qwen3-8B", Name: "Qwen3-8B"})
		if err != nil {
			t.Fatal(err)
		}
		mine, theirs := referencedByTwoTenants(t, st, func(d *Deployment) { d.ModelID = model.ID })
		refuseTenantTwo(t, st)
		before := len(storedAudit(t, st))
		a := testAudit
		a.Mark = NewAuditMark()
		_, err = st.DeleteModels(a, []uint{model.ID}, true, platformAdmin)
		kept(t, st, before, a, err)
		if err := st.DB().First(&Model{}, model.ID).Error; err != nil {
			t.Fatalf("model: %v, want it kept", err)
		}
		assertDeploymentsKept(t, st, mine, theirs)
	})
}
