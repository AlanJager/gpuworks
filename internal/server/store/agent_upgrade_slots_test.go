package store

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
)

// queuedAgentUpgrade creates a batch whose nodes are all queued and returns
// its id and the item id of each node.
func queuedAgentUpgrade(t *testing.T, st *Store, key string, heldSince time.Time, nodes ...string) (uint, map[string]uint) {
	t.Helper()
	items := make([]AgentUpgradeItem, 0, len(nodes))
	for _, n := range nodes {
		items = append(items, AgentUpgradeItem{NodeUUID: n, Name: "host-" + n, Phase: "queued"})
	}
	run, err := st.CreateAgentUpgrade(&AgentUpgradeRun{IdempotencyKey: key, RequestFingerprint: key, TargetVersion: "target"}, items, time.Now().UTC(), heldSince)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := st.AgentUpgradeItems(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]uint{}
	for _, i := range saved {
		ids[i.NodeUUID] = i.ID
	}
	return run.ID, ids
}

// Concurrent claimers — passes of one runner, or two servers that each
// believe they lead — never put more upgrades in slots than the limit,
// whichever of the two claims they take (ADR 0090 decision 4).
func TestAgentUpgradeClaimsKeepAtMostTheSlotLimit(t *testing.T) {
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	nodes := []string{"n1", "n2", "n3", "n4", "n5", "n6"}
	_, ids := queuedAgentUpgrade(t, st, "six", time.Time{}, nodes...)
	slots := AgentUpgradeSlots{Limit: 3, RunLimit: 3}
	var wg sync.WaitGroup
	results := make(chan bool, len(nodes))
	failures := make(chan error, len(nodes))
	for index, n := range nodes {
		wg.Add(1)
		go func(index int, id uint) {
			defer wg.Done()
			var ok bool
			var err error
			if index%2 == 0 {
				ok, err = st.ClaimAgentUpgrade(id, "session", now, now.Add(time.Minute), slots)
			} else {
				ok, err = st.ClaimAgentUpgradeDrain(id, now, slots)
			}
			if err != nil {
				failures <- err
			}
			results <- ok
		}(index, ids[n])
	}
	wg.Wait()
	close(results)
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	claimed := 0
	for ok := range results {
		if ok {
			claimed++
		}
	}
	if claimed != 3 {
		t.Fatalf("claimed %d upgrades at once; want the limit of 3", claimed)
	}
	holders, err := st.AgentUpgradeSlotHolders(time.Time{})
	if err != nil || len(holders) != 3 {
		t.Fatalf("holders = %+v, %v; want 3", holders, err)
	}
	// A confirmed upgrade frees its slot, for one more claim and no second.
	if _, err := st.UpdateAgentUpgradeItem(holders[0].ID, []string{"transferring", "draining"}, map[string]any{"phase": "succeeded", "finished_at": now}); err != nil {
		t.Fatal(err)
	}
	var queued []uint
	pending, err := st.AgentUpgradePendingItems()
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range pending {
		if i.Phase == "queued" {
			queued = append(queued, i.ID)
		}
	}
	if len(queued) != 3 {
		t.Fatalf("queued = %v; want the 3 not claimed", queued)
	}
	if ok, err := st.ClaimAgentUpgrade(queued[0], "session", now, now.Add(time.Minute), slots); err != nil || !ok {
		t.Fatalf("claim into the freed slot = %v, %v; want it taken", ok, err)
	}
	if ok, err := st.ClaimAgentUpgradeDrain(queued[1], now, slots); err != nil || ok {
		t.Fatalf("claim past the limit = %v, %v; want it refused", ok, err)
	}
}

// Nodes that serve one deployment are never in slots together: a claim
// names the nodes it conflicts with and is refused while one of them holds
// a slot — an unknown outcome within its hold included — while an unrelated
// node goes meanwhile.
func TestAgentUpgradeClaimRefusesANodeThatConflictsWithAHolder(t *testing.T) {
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	_, ids := queuedAgentUpgrade(t, st, "three", time.Time{}, "n1", "n2", "n3")
	open := AgentUpgradeSlots{Limit: 8, RunLimit: 8}
	if ok, err := st.ClaimAgentUpgrade(ids["n1"], "s1", now, now.Add(time.Minute), open); err != nil || !ok {
		t.Fatalf("claim n1 = %v, %v", ok, err)
	}
	withN1 := AgentUpgradeSlots{Limit: 8, RunLimit: 8, Conflicts: []string{"n1"}}
	if ok, err := st.ClaimAgentUpgrade(ids["n2"], "s2", now, now.Add(time.Minute), withN1); err != nil || ok {
		t.Fatalf("claim n2 beside n1 = %v, %v; want refused", ok, err)
	}
	if ok, err := st.ClaimAgentUpgradeDrain(ids["n3"], now, AgentUpgradeSlots{Limit: 8, RunLimit: 8, Conflicts: []string{"n9"}}); err != nil || !ok {
		t.Fatalf("claim unrelated n3 = %v, %v; want taken", ok, err)
	}
	if _, err := st.UpdateAgentUpgradeItem(ids["n1"], []string{"transferring"}, map[string]any{"phase": "unconfirmed", "finished_at": now}); err != nil {
		t.Fatal(err)
	}
	withN1.HeldSince = now
	if ok, err := st.ClaimAgentUpgrade(ids["n2"], "s2", now, now.Add(time.Minute), withN1); err != nil || ok {
		t.Fatalf("claim n2 while n1 is unknown within its hold = %v, %v; want refused", ok, err)
	}
	withN1.HeldSince = now.Add(time.Second)
	if ok, err := st.ClaimAgentUpgrade(ids["n2"], "s2", now, now.Add(time.Minute), withN1); err != nil || !ok {
		t.Fatalf("claim n2 after n1's hold = %v, %v; want taken", ok, err)
	}
}

// A node whose earlier upgrade still holds a slot is not claimed again, by
// a later batch, whatever the claimer names as conflicts; the later batch's
// other nodes go meanwhile.
func TestAgentUpgradeClaimRefusesANodeWhoseEarlierUpgradeHoldsItsSlot(t *testing.T) {
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	first, ids := queuedAgentUpgrade(t, st, "first", time.Time{}, "n1", "n2")
	if ok, err := st.ClaimAgentUpgrade(ids["n1"], "s1", now, now.Add(time.Minute), AgentUpgradeSlots{Limit: 8, RunLimit: 8}); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if err := st.StopAgentUpgrade(first, now, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateAgentUpgradeItem(ids["n1"], []string{"transferring"}, map[string]any{"phase": "unconfirmed", "finished_at": now}); err != nil {
		t.Fatal(err)
	}
	_, later := queuedAgentUpgrade(t, st, "second", now.Add(time.Second), "n1", "n3")
	slots := AgentUpgradeSlots{Limit: 8, RunLimit: 8, HeldSince: now}
	if ok, err := st.ClaimAgentUpgrade(later["n1"], "s1b", now, now.Add(time.Minute), slots); err != nil || ok {
		t.Fatalf("claim n1 again within its earlier hold = %v, %v; want refused", ok, err)
	}
	if ok, err := st.ClaimAgentUpgrade(later["n3"], "s3", now, now.Add(time.Minute), slots); err != nil || !ok {
		t.Fatalf("claim n3 = %v, %v; want taken", ok, err)
	}
	slots.HeldSince = now.Add(time.Second)
	if ok, err := st.ClaimAgentUpgrade(later["n1"], "s1b", now, now.Add(time.Minute), slots); err != nil || !ok {
		t.Fatalf("claim n1 after its hold = %v, %v; want taken", ok, err)
	}
}

// A batch's own limit counts only its upgrades in flight: with a limit of 1
// a second node of the batch is refused while the first is in flight, and
// claimed once the first ends with an unknown outcome — which still counts
// toward the platform's slots and holds its node.
func TestAgentUpgradeClaimHoldsABatchToItsOwnLimit(t *testing.T) {
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	run, ids := queuedAgentUpgrade(t, st, "canary", time.Time{}, "n1", "n2", "n3")
	first := AgentUpgradeSlots{Limit: 2, RunLimit: 1, HeldSince: now}
	if ok, err := st.ClaimAgentUpgrade(ids["n1"], "s1", now, now.Add(time.Minute), first); err != nil || !ok {
		t.Fatalf("claim the first node = %v, %v", ok, err)
	}
	if ok, err := st.ClaimAgentUpgradeDrain(ids["n2"], now, first); err != nil || ok {
		t.Fatalf("claim a second node of the batch = %v, %v; want refused", ok, err)
	}
	if _, err := st.UpdateAgentUpgradeItem(ids["n1"], []string{"transferring"}, map[string]any{"phase": "unconfirmed", "finished_at": now}); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.ClaimAgentUpgrade(ids["n2"], "s2", now, now.Add(time.Minute), first); err != nil || !ok {
		t.Fatalf("claim n2 once n1 is unknown = %v, %v; want taken", ok, err)
	}
	// The unknown n1 and n2 fill the platform's two slots.
	if ok, err := st.ClaimAgentUpgrade(ids["n3"], "s3", now, now.Add(time.Minute), AgentUpgradeSlots{Limit: 2, RunLimit: 2, HeldSince: now}); err != nil || ok {
		t.Fatalf("claim n3 with both slots held = %v, %v; want refused", ok, err)
	}
	if holders, err := st.AgentUpgradeSlotHolders(now); err != nil || len(holders) != 2 || holders[0].NodeUUID != "n1" {
		t.Fatalf("holders = %+v, %v; want the unknown n1 still counted with n2", holders, err)
	}
	if successes, err := st.AgentUpgradeRunsWithSuccess([]uint{run}); err != nil || successes[run] {
		t.Fatalf("successes = %v, %v; an unknown outcome is no success", successes, err)
	}
}

// A batch has a success once a node of it is on the target: succeeded, or
// an unknown outcome later verified as target_registered. Other
// verifications are not.
func TestAgentUpgradeRunsWithSuccess(t *testing.T) {
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	settle := func(key, phase, code string) uint {
		t.Helper()
		run, ids := queuedAgentUpgrade(t, st, key, time.Time{}, "n-"+key)
		id := ids["n-"+key]
		if ok, err := st.ClaimAgentUpgrade(id, "s", now, now.Add(time.Minute), AgentUpgradeSlots{Limit: 8, RunLimit: 8}); err != nil || !ok {
			t.Fatalf("claim %s = %v, %v", key, ok, err)
		}
		if _, err := st.UpdateAgentUpgradeItem(id, []string{"transferring"}, map[string]any{"phase": phase, "finished_at": now}); err != nil {
			t.Fatal(err)
		}
		if code != "" {
			if ok, err := st.VerifyAgentUpgrade(id, now, "system", code, ""); err != nil || !ok {
				t.Fatalf("verify %s = %v, %v", key, ok, err)
			}
		}
		if err := st.StopAgentUpgrade(run, now, "admin"); err != nil {
			t.Fatal(err)
		}
		return run
	}
	succeeded := settle("succeeded", "succeeded", "")
	registered := settle("registered", "unconfirmed", "target_registered")
	rolledBack := settle("rolled-back", "unconfirmed", "rolled_back")
	failed := settle("failed", "failed", "")
	got, err := st.AgentUpgradeRunsWithSuccess([]uint{succeeded, registered, rolledBack, failed})
	if err != nil {
		t.Fatal(err)
	}
	want := map[uint]bool{succeeded: true, registered: true}
	if len(got) != len(want) || !got[succeeded] || !got[registered] {
		t.Fatalf("successes = %v; want %v", got, want)
	}
	if got, err := st.AgentUpgradeRunsWithSuccess(nil); err != nil || len(got) != 0 {
		t.Fatalf("no runs = %v, %v; want nothing read", got, err)
	}
}

// deploymentsFixture is nodes a, b, c, d and a model to deploy.
func deploymentsFixture(t *testing.T) (*Store, map[string]*Node, uint) {
	t.Helper()
	st := newTestStore(t)
	nodes := map[string]*Node{}
	for _, uuid := range []string{"a", "b", "c", "d"} {
		n, err := st.RegisterNode(uuid, HashToken(uuid), uuid)
		if err != nil {
			t.Fatal(err)
		}
		nodes[uuid] = n
	}
	model, err := st.UpsertModel(&Model{Source: "huggingface", SourceID: "org/m", Revision: "main", Name: "m"})
	if err != nil {
		t.Fatal(err)
	}
	return st, nodes, model.ID
}

func pairSet(t *testing.T, pairs []DeploymentOnNode) map[DeploymentOnNode]bool {
	t.Helper()
	out := map[DeploymentOnNode]bool{}
	for _, p := range pairs {
		if out[p] {
			t.Fatalf("pairs %+v repeat %+v", pairs, p)
		}
		out[p] = true
	}
	return out
}

// Where a deployment sits (ADR 0090 decision 2): its instance rows in any
// state, its node_id, and its stored node list, a stopped or pending
// multi-node deployment with no instance rows included. Only the nodes
// asked about are returned, and a list of several nodes that does not
// decode is reported rather than read as naming any node.
func TestDeploymentsOnNodesReadsEverySourceOfWhereADeploymentSits(t *testing.T) {
	st, n, model := deploymentsFixture(t)
	create := func(d Deployment) uint {
		t.Helper()
		d.ModelID, d.Engine = model, "vllm"
		saved, err := st.CreateDeployment(&d)
		if err != nil {
			t.Fatal(err)
		}
		return saved.ID
	}
	spread := create(Deployment{NodeID: n["a"].ID, NodeIDs: fmt.Sprintf("[%d]", n["a"].ID), ServedName: "spread", State: "active"})
	stopped := create(Deployment{NodeID: n["b"].ID, NodeIDs: fmt.Sprintf("[%d,%d]", n["b"].ID, n["c"].ID), NNodes: 2, ServedName: "stopped", State: "stopped"})
	torn := create(Deployment{NodeID: n["d"].ID, NodeIDs: "[1,2", ServedName: "torn", State: "active"})
	for index, i := range []Instance{
		{DeploymentID: spread, NodeID: n["a"].ID, State: "running"},
		{DeploymentID: spread, NodeID: n["b"].ID, State: "stopped"},
	} {
		i.UUID = fmt.Sprintf("i%d", index)
		if _, err := st.CreateInstance(&i); err != nil {
			t.Fatal(err)
		}
	}
	got, unreadable, err := st.DeploymentsOnNodes([]string{"a", "b", "c", "d"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[DeploymentOnNode]bool{
		{DeploymentID: spread, NodeUUID: "a"}: true, {DeploymentID: spread, NodeUUID: "b"}: true,
		{DeploymentID: stopped, NodeUUID: "b"}: true, {DeploymentID: stopped, NodeUUID: "c"}: true,
		{DeploymentID: torn, NodeUUID: "d"}: true,
	}
	if set := pairSet(t, got); len(set) != len(want) {
		t.Fatalf("got %+v; want %v", got, want)
	} else {
		for w := range want {
			if !set[w] {
				t.Fatalf("got %+v; want %v", got, want)
			}
		}
	}
	if len(unreadable) != 1 || unreadable[0] != torn {
		t.Fatalf("unreadable = %v; want the torn list reported", unreadable)
	}
	if got, _, err := st.DeploymentsOnNodes([]string{"c"}); err != nil || len(got) != 1 || got[0] != (DeploymentOnNode{DeploymentID: stopped, NodeUUID: "c"}) {
		t.Fatalf("c alone = %+v, %v; want only the deployment that names it", got, err)
	}
	if got, unreadable, err := st.DeploymentsOnNodes(nil); err != nil || len(got) != 0 || len(unreadable) != 0 {
		t.Fatalf("no nodes = %+v, %v, %v; want nothing read", got, unreadable, err)
	}
}

// The stored lists are read only where they can name a node other than the
// deployment's own: create writes `[node_id]` for every single-node
// deployment, `null` and `[]` name nothing, and old rows are NULL, so none
// of those is read; a one-node list that is not the node_id — an edit moved
// the node — still is.
func TestDeploymentsOnNodesReadsOnlyListsThatCanNameAnotherNode(t *testing.T) {
	st, n, model := deploymentsFixture(t)
	create := func(name, nodeIDs string, node uint) uint {
		t.Helper()
		d, err := st.CreateDeployment(&Deployment{ModelID: model, Engine: "vllm", NodeID: node, NodeIDs: nodeIDs, ServedName: name, State: "active"})
		if err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	for i := 0; i < 20; i++ {
		create(fmt.Sprintf("s%d", i), fmt.Sprintf("[%d]", n["a"].ID), n["a"].ID)
	}
	create("null", "null", n["a"].ID)
	create("empty", "[]", n["a"].ID)
	legacy := create("legacy", "", n["a"].ID)
	if err := st.DB().Exec("UPDATE deployments SET node_ids = NULL WHERE id = ?", legacy).Error; err != nil {
		t.Fatal(err)
	}
	multi := create("multi", fmt.Sprintf("[%d,%d]", n["a"].ID, n["b"].ID), n["a"].ID)
	moved := create("moved", fmt.Sprintf("[%d]", n["c"].ID), n["a"].ID)
	var listed int64 = -1
	if err := st.DB().Callback().Query().After("gorm:query").Register("test:count-listed", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "node_ids NOT IN") {
			listed = tx.Statement.RowsAffected
		}
	}); err != nil {
		t.Fatal(err)
	}
	got, _, err := st.DeploymentsOnNodes([]string{"b", "c"})
	if err != nil {
		t.Fatal(err)
	}
	if listed != 2 {
		t.Fatalf("the stored lists read %d deployment(s); want the multi-node one and the moved one", listed)
	}
	set := pairSet(t, got)
	if len(set) != 2 || !set[DeploymentOnNode{DeploymentID: multi, NodeUUID: "b"}] || !set[DeploymentOnNode{DeploymentID: moved, NodeUUID: "c"}] {
		t.Fatalf("got %+v; want multi on b and moved on c", got)
	}
}
