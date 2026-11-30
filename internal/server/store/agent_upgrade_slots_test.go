package store

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// queuedAgentUpgrade creates a batch whose nodes are all queued and returns
// its id and the item id of each node.
func queuedAgentUpgrade(t *testing.T, st *Store, key string, nodes ...string) (uint, map[string]uint) {
	t.Helper()
	items := make([]AgentUpgradeItem, 0, len(nodes))
	for _, n := range nodes {
		items = append(items, AgentUpgradeItem{NodeUUID: n, Name: "host-" + n, Phase: "queued"})
	}
	run, err := st.CreateAgentUpgrade(&AgentUpgradeRun{IdempotencyKey: key, RequestFingerprint: key, TargetVersion: "target"}, items, time.Now().UTC())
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

// Concurrent claimers — reconcile passes, or two servers that each believe
// they lead — never put more attempts in flight than the limit, whichever of
// the two claims (straight to the transfer, or into the drain) they take.
func TestAgentUpgradeClaimsKeepAtMostTheSlotLimitInFlight(t *testing.T) {
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	nodes := []string{"n1", "n2", "n3", "n4", "n5", "n6"}
	_, ids := queuedAgentUpgrade(t, st, "six", nodes...)
	slots := AgentUpgradeSlots{Limit: 3}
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
		t.Fatalf("claimed %d attempts at once; want the limit of 3", claimed)
	}
	holders, err := st.AgentUpgradeSlotHolders(time.Time{})
	if err != nil || len(holders) != 3 {
		t.Fatalf("holders = %+v, %v; want 3", holders, err)
	}
	// A confirmed attempt frees its slot, for one more claim and no second.
	if _, err := st.UpdateAgentUpgradeItem(holders[0].ID, []string{"transferring", "draining"}, map[string]any{"phase": "succeeded", "finished_at": now}); err != nil {
		t.Fatal(err)
	}
	pending, err := st.AgentUpgradePendingItems()
	if err != nil {
		t.Fatal(err)
	}
	var queued []uint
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

// Nodes that serve one deployment are never in flight together: a claim
// names the nodes it conflicts with, and is refused while any of them holds
// a slot — an unconfirmed attempt within its hold included — while an
// unrelated node goes meanwhile.
func TestAgentUpgradeClaimRefusesANodeThatSharesADeploymentWithAHolder(t *testing.T) {
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	_, ids := queuedAgentUpgrade(t, st, "three", "n1", "n2", "n3")
	if ok, err := st.ClaimAgentUpgrade(ids["n1"], "s1", now, now.Add(time.Minute), AgentUpgradeSlots{Limit: 8}); err != nil || !ok {
		t.Fatalf("claim n1 = %v, %v", ok, err)
	}
	withN1 := AgentUpgradeSlots{Limit: 8, Conflicts: []string{"n1"}}
	if ok, err := st.ClaimAgentUpgrade(ids["n2"], "s2", now, now.Add(time.Minute), withN1); err != nil || ok {
		t.Fatalf("claim n2 beside n1 = %v, %v; want refused", ok, err)
	}
	if ok, err := st.ClaimAgentUpgradeDrain(ids["n3"], now, AgentUpgradeSlots{Limit: 8, Conflicts: []string{"n9"}}); err != nil || !ok {
		t.Fatalf("claim unrelated n3 = %v, %v; want taken", ok, err)
	}
	if _, err := st.UpdateAgentUpgradeItem(ids["n1"], []string{"transferring"}, map[string]any{"phase": "unconfirmed", "finished_at": now}); err != nil {
		t.Fatal(err)
	}
	withN1.HeldSince = now
	if ok, err := st.ClaimAgentUpgrade(ids["n2"], "s2", now, now.Add(time.Minute), withN1); err != nil || ok {
		t.Fatalf("claim n2 while n1 is unconfirmed within its hold = %v, %v; want refused", ok, err)
	}
	withN1.HeldSince = now.Add(time.Second)
	if ok, err := st.ClaimAgentUpgrade(ids["n2"], "s2", now, now.Add(time.Minute), withN1); err != nil || !ok {
		t.Fatalf("claim n2 after n1's hold = %v, %v; want taken", ok, err)
	}
}

// A node whose earlier attempt still holds its slot is not upgraded again by
// a later batch until that hold ends, whatever the claimer says it conflicts
// with; the later batch's other nodes go meanwhile. A batch can be created
// while attempts are in flight: only another batch's queue refuses it.
func TestAgentUpgradeClaimRefusesANodeWhoseEarlierAttemptHoldsItsSlot(t *testing.T) {
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	first, ids := queuedAgentUpgrade(t, st, "first", "n1", "n2")
	if ok, err := st.ClaimAgentUpgrade(ids["n1"], "s1", now, now.Add(time.Minute), AgentUpgradeSlots{Limit: 8}); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	if _, err := st.CreateAgentUpgrade(&AgentUpgradeRun{IdempotencyKey: "second", RequestFingerprint: "second"}, []AgentUpgradeItem{{NodeUUID: "n3", Phase: "queued"}}, now); !errors.Is(err, ErrAgentUpgradeConflict) {
		t.Fatalf("create beside another batch's queue = %v; want a conflict", err)
	}
	if err := st.StopAgentUpgrade(first, now, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateAgentUpgradeItem(ids["n1"], []string{"transferring"}, map[string]any{"phase": "unconfirmed", "finished_at": now}); err != nil {
		t.Fatal(err)
	}
	_, later := queuedAgentUpgrade(t, st, "second", "n1", "n3")
	slots := AgentUpgradeSlots{Limit: 8, HeldSince: now}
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

// The conflicts are read in one query per scheduling pass: every deployment
// with an instance on one of the nodes asked about, with those nodes.
func TestDeploymentsOnNodesReadsOnlyTheNodesAskedAbout(t *testing.T) {
	st := newTestStore(t)
	node := func(uuid string) *Node {
		n, err := st.RegisterNode(uuid, HashToken(uuid), uuid)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	a, b, c := node("a"), node("b"), node("c")
	model, err := st.UpsertModel(&Model{Source: "huggingface", SourceID: "org/m", Revision: "main", Name: "m"})
	if err != nil {
		t.Fatal(err)
	}
	deployment := func(name string, node uint) uint {
		d, err := st.CreateDeployment(&Deployment{ModelID: model.ID, NodeID: node, ServedName: name, Engine: "vllm", State: "active"})
		if err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	spread, pd := deployment("spread", a.ID), deployment("pd", c.ID)
	for index, i := range []Instance{
		{DeploymentID: spread, NodeID: a.ID, State: "running"},
		{DeploymentID: spread, NodeID: b.ID, State: "running"},
		{DeploymentID: spread, NodeID: b.ID, State: "running"},
		{DeploymentID: pd, NodeID: c.ID, State: "running", Role: "prefill"},
		{DeploymentID: pd, NodeID: b.ID, State: "running", Role: "decode"},
	} {
		i.UUID = fmt.Sprintf("i%d", index)
		if _, err := st.CreateInstance(&i); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.DeploymentsOnNodes([]string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[DeploymentOnNode]bool{{DeploymentID: spread, NodeUUID: "a"}: true, {DeploymentID: spread, NodeUUID: "b"}: true, {DeploymentID: pd, NodeUUID: "b"}: true}
	if len(got) != len(want) {
		t.Fatalf("got %+v; want %v", got, want)
	}
	for _, g := range got {
		if !want[g] {
			t.Fatalf("got %+v; want %v", got, want)
		}
	}
	if got, err := st.DeploymentsOnNodes(nil); err != nil || len(got) != 0 {
		t.Fatalf("no nodes = %+v, %v; want nothing read", got, err)
	}
}

// A batch whose first node has not succeeded yet is claimed under a limit of
// its own: one attempt of the batch in flight, whatever the fleet's slots
// allow, an unconfirmed attempt within its hold included; other batches are
// not held by it.
func TestAgentUpgradeClaimHoldsABatchToItsOwnLimit(t *testing.T) {
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	run, ids := queuedAgentUpgrade(t, st, "canary", "n1", "n2", "n3")
	canary := AgentUpgradeSlots{Limit: 8, RunLimit: 1, HeldSince: now}
	if ok, err := st.ClaimAgentUpgrade(ids["n1"], "s1", now, now.Add(time.Minute), canary); err != nil || !ok {
		t.Fatalf("claim the first node = %v, %v", ok, err)
	}
	if ok, err := st.ClaimAgentUpgradeDrain(ids["n2"], now, canary); err != nil || ok {
		t.Fatalf("claim a second node of the batch = %v, %v; want refused", ok, err)
	}
	if _, err := st.UpdateAgentUpgradeItem(ids["n1"], []string{"transferring"}, map[string]any{"phase": "unconfirmed", "finished_at": now}); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.ClaimAgentUpgrade(ids["n2"], "s2", now, now.Add(time.Minute), canary); err != nil || ok {
		t.Fatalf("claim beside an unconfirmed first node within its hold = %v, %v; want refused", ok, err)
	}
	if successes, err := st.AgentUpgradeRunsWithSuccess([]uint{run}); err != nil || successes[run] {
		t.Fatalf("successes = %v, %v; an unconfirmed attempt is not a success", successes, err)
	}
	if _, err := st.VerifyAgentUpgrade(ids["n1"], now, "system", "target_registered", ""); err != nil {
		t.Fatal(err)
	}
	if successes, err := st.AgentUpgradeRunsWithSuccess([]uint{run, run + 1}); err != nil || !successes[run] || successes[run+1] {
		t.Fatalf("successes = %v, %v; want the batch, seen later on its target, opened", successes, err)
	}
	opened := AgentUpgradeSlots{Limit: 8, HeldSince: now}
	if ok, err := st.ClaimAgentUpgrade(ids["n2"], "s2", now, now.Add(time.Minute), opened); err != nil || !ok {
		t.Fatalf("claim n2 = %v, %v", ok, err)
	}
	if ok, err := st.ClaimAgentUpgrade(ids["n3"], "s3", now, now.Add(time.Minute), opened); err != nil || !ok {
		t.Fatalf("claim n3 beside n2 once the batch is open = %v, %v", ok, err)
	}
	if successes, err := st.AgentUpgradeRunsWithSuccess(nil); err != nil || len(successes) != 0 {
		t.Fatalf("no runs = %v, %v; want nothing read", successes, err)
	}
}

// The nodes a deployment names — its node, and the nodes its replica units
// or ranks are stored on — count as serving it even with no instance row
// there: a stopped or pending multi-node deployment keeps its nodes apart.
// A list that does not decode is ignored, not an error for the whole read.
func TestDeploymentsOnNodesIncludesTheNodesADeploymentNames(t *testing.T) {
	st := newTestStore(t)
	node := func(uuid string) *Node {
		n, err := st.RegisterNode(uuid, HashToken(uuid), uuid)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	a, b, c, d := node("a"), node("b"), node("c"), node("d")
	model, err := st.UpsertModel(&Model{Source: "huggingface", SourceID: "org/m", Revision: "main", Name: "m"})
	if err != nil {
		t.Fatal(err)
	}
	stopped, err := st.CreateDeployment(&Deployment{ModelID: model.ID, NodeID: a.ID, NodeIDs: fmt.Sprintf("[%d,%d]", a.ID, b.ID), ServedName: "stopped", Engine: "vllm", State: "stopped", NNodes: 2})
	if err != nil {
		t.Fatal(err)
	}
	single, err := st.CreateDeployment(&Deployment{ModelID: model.ID, NodeID: c.ID, ServedName: "single", Engine: "vllm", State: "pending"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateDeployment(&Deployment{ModelID: model.ID, NodeID: d.ID, NodeIDs: "not json", ServedName: "broken", Engine: "vllm", State: "active"}); err != nil {
		t.Fatal(err)
	}
	got, err := st.DeploymentsOnNodes([]string{"a", "b", "c", "d"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[DeploymentOnNode]bool{{DeploymentID: stopped.ID, NodeUUID: "a"}: true, {DeploymentID: stopped.ID, NodeUUID: "b"}: true, {DeploymentID: single.ID, NodeUUID: "c"}: true}
	seen := map[DeploymentOnNode]bool{}
	for _, g := range got {
		seen[g] = true
	}
	for w := range want {
		if !seen[w] {
			t.Fatalf("got %+v; want %v among them", got, want)
		}
	}
	if len(got) != len(seen) {
		t.Fatalf("got %+v; want each pair once", got)
	}
	if got, err := st.DeploymentsOnNodes([]string{"b"}); err != nil || len(got) != 1 || got[0] != (DeploymentOnNode{DeploymentID: stopped.ID, NodeUUID: "b"}) {
		t.Fatalf("b alone = %+v, %v; want only the deployment that names it", got, err)
	}
}
