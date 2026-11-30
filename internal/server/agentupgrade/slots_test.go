package agentupgrade

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// confirm makes the node's agent come back on the target, on a new formal
// session.
func (f *fixture) confirm(uuid string) {
	f.tr.set(uuid, Connection{SessionID: "new-" + uuid, Version: "target", Ready: true, Caps: []string{proto.CapUpgradePush}})
}

// phases is each node's stage in the batch.
func (f *fixture) phases(t *testing.T, runID uint) map[string]string {
	t.Helper()
	items, err := f.st.AgentUpgradeItems(runID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, i := range items {
		out[i.NodeUUID] = i.Phase
	}
	return out
}

// inFlight is the nodes of the batch in an active stage.
func (f *fixture) inFlight(t *testing.T, runID uint) []string {
	t.Helper()
	items, err := f.st.AgentUpgradeItems(runID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, i := range items {
		if activePhase(i.Phase) {
			out = append(out, i.NodeUUID)
		}
	}
	return out
}

// waitOf is why the batch's queued node waits, as the console reads it.
func (f *fixture) waitOf(t *testing.T, runID uint, uuid string) *Wait {
	t.Helper()
	page, err := f.s.Items(context.Background(), runID, 1, 200, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range page.Items {
		if i.Record.NodeUUID == uuid {
			return i.Wait
		}
	}
	t.Fatalf("%s is not in batch %d", uuid, runID)
	return nil
}

// instanceOn gives a node an instance of the fixture's deployment numbered
// dep, shaped by shape (a rank of a multi-node group, a PD role unit).
func (f *fixture) instanceOn(t *testing.T, uuid, instance string, dep uint, shape func(*store.Instance)) {
	t.Helper()
	f.servesOn(t, uuid, instance, dep)
	i, err := f.st.InstanceByUUID(instance)
	if err != nil {
		t.Fatal(err)
	}
	shape(i)
	if err := f.st.DB().Save(i).Error; err != nil {
		t.Fatal(err)
	}
}

// Six nodes that serve nothing, three slots: three go at once, the others
// wait for a slot and say so, and a confirmed node's slot goes to the next
// one in the queue's order.
func TestFreeNodesGoAsManyAtATimeAsThereAreSlots(t *testing.T) {
	f := newSlotsFixture(t, 6, true, 3)
	r := f.create(t, "six", nil, 0)
	f.tick(t)
	if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n1,n2,n3" {
		t.Fatalf("in flight = %v; want the first three of the queue", got)
	}
	if f.tr.count() != 3 {
		t.Fatalf("calls = %v; want three transfers", f.tr.callList())
	}
	for _, n := range []string{"n4", "n5", "n6"} {
		if w := f.waitOf(t, r.Record.ID, n); w == nil || w.Code != WaitSlotsFull {
			t.Fatalf("%s waits for %+v; want a free slot", n, w)
		}
	}
	view, err := f.s.Get(context.Background(), r.Record.ID)
	if err != nil || view.Slots.Limit != 3 || len(view.Slots.Holders) != 3 || view.Slots.Holders[0].NodeUUID != "n1" || view.Slots.Holders[0].Phase != "waiting_registration" {
		t.Fatalf("slots = %+v, %v; want the three holders", view.Slots, err)
	}
	f.tick(t)
	if f.tr.count() != 3 {
		t.Fatalf("a pass with every slot held dispatched: %v", f.tr.callList())
	}
	f.confirm("n2")
	f.tick(t)
	if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n1,n3,n4" {
		t.Fatalf("in flight = %v; want n2's slot given to n4", got)
	}
	if p := f.phases(t, r.Record.ID); p["n2"] != "succeeded" || p["n5"] != "queued" {
		t.Fatalf("phases = %v", p)
	}
	for _, n := range []string{"n1", "n3", "n4", "n5", "n6"} {
		f.confirm(n)
		f.tick(t)
	}
	f.tick(t)
	for n, phase := range f.phases(t, r.Record.ID) {
		if phase != "succeeded" {
			t.Fatalf("%s = %s; want every node upgraded", n, phase)
		}
	}
}

// Nodes that serve one deployment — replicas spread over nodes, the ranks of
// a multi-node group, the role units of a PD deployment — are never in flight
// together, so the upgrade never takes all of a deployment down; an
// unrelated node goes meanwhile, and the waiting node goes once its sibling
// is confirmed.
func TestNodesOfOneDeploymentAreNeverInFlightTogether(t *testing.T) {
	shapes := map[string]func(*store.Instance){
		"replicas": func(*store.Instance) {},
		"ranks": func(i *store.Instance) {
			i.DistGroup, i.NNodes = "group-7", 2
			if i.UUID == "b" {
				i.DistRole, i.NodeRank, i.Headless, i.APIPort = "follower", 1, true, 0
			} else {
				i.DistRole = "leader"
			}
		},
		"pd": func(i *store.Instance) {
			i.Role = "prefill"
			if i.UUID == "b" {
				i.Role = "decode"
			}
		},
	}
	for name, shape := range shapes {
		t.Run(name, func(t *testing.T) {
			f := newSlotsFixture(t, 3, true, 3)
			f.instanceOn(t, "n1", "a", 7, shape)
			f.instanceOn(t, "n2", "b", 7, shape)
			r := f.create(t, "shared", nil, 0)
			f.tick(t)
			if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n1,n3" {
				t.Fatalf("in flight = %v; want n1 and the unrelated n3, not n2", got)
			}
			if w := f.waitOf(t, r.Record.ID, "n2"); w == nil || w.Code != WaitConflictsWith || w.NodeUUID != "n1" || w.Name != "n1" || w.RunID != r.Record.ID {
				t.Fatalf("n2 waits for %+v; want n1, which serves its deployment", w)
			}
			f.confirm("n3")
			f.tick(t)
			if p := f.phases(t, r.Record.ID); p["n2"] != "queued" {
				t.Fatalf("n2 = %s with n1 still in flight; want it queued", p["n2"])
			}
			f.confirm("n1")
			f.tick(t)
			if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n2" {
				t.Fatalf("in flight = %v; want n2 once n1 was confirmed", got)
			}
		})
	}
}

// One node whose outcome stays unknown holds its own slot for the hold, not
// the batch: the other slots go on to the next nodes.
func TestAnUnconfirmedAttemptHoldsOnlyItsOwnSlot(t *testing.T) {
	f := newSlotsFixture(t, 4, true, 2)
	r := f.create(t, "four", nil, 0)
	f.tick(t)
	f.confirm("n2")
	f.tick(t)
	if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n1,n3" {
		t.Fatalf("in flight = %v", got)
	}
	// n1 never comes back. Its deadline passes with n3's still ahead.
	f.now = f.now.Add(90 * time.Second)
	if _, err := f.st.UpdateAgentUpgradeItem(f.item(t, r.Record.ID, "n3").ID, []string{"waiting_registration"}, map[string]any{"deadline_at": f.now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	f.tick(t)
	if i := f.item(t, r.Record.ID, "n1"); i.Phase != "unconfirmed" {
		t.Fatalf("n1 = %+v; want it unconfirmed", i)
	}
	if w := f.waitOf(t, r.Record.ID, "n4"); w == nil || w.Code != WaitSlotsFull {
		t.Fatalf("n4 waits for %+v; want a slot: n1 still holds its own", w)
	}
	f.confirm("n3")
	f.tick(t)
	if i := f.item(t, r.Record.ID, "n4"); !activePhase(i.Phase) {
		t.Fatalf("n4 = %+v; want it dispatched beside the unconfirmed n1", i)
	}
	if run, err := f.st.AgentUpgradeRun(r.Record.ID); err != nil || run.PauseReason != "" {
		t.Fatalf("run = %+v, %v; one unknown outcome must not pause the batch", run, err)
	}
}

// A node that went offline before its dispatch is skipped and gives its slot
// to the next node in the same pass; a node whose transfer breaks holds its
// own slot while its outcome is observed, and the others go on.
func TestFailuresOfOneNodeDoNotIdleTheOtherSlots(t *testing.T) {
	f := newSlotsFixture(t, 4, true, 2)
	r := f.create(t, "four", nil, 0)
	f.tr.mu.Lock()
	delete(f.tr.connections, "n1")
	f.tr.failFor = map[string]error{"n2": errors.New("data lane reset")}
	f.tr.mu.Unlock()
	f.tick(t)
	p := f.phases(t, r.Record.ID)
	if p["n1"] != "skipped" || p["n2"] != "observing_recovery" || p["n3"] != "waiting_registration" || p["n4"] != "queued" {
		t.Fatalf("phases = %v; want n1 skipped, n2 observed after its broken transfer, n3 dispatched", p)
	}
	if i := f.item(t, r.Record.ID, "n2"); i.Reason != "transport_uncertain" {
		t.Fatalf("n2 = %+v", i)
	}
	f.confirm("n3")
	f.tick(t)
	if i := f.item(t, r.Record.ID, "n4"); !activePhase(i.Phase) {
		t.Fatalf("n4 = %+v; want it dispatched", i)
	}
}

// A restart in the middle of a batch keeps the slots as they were persisted:
// the attempts it finds in flight are observed, not sent again, and hold
// their slots; the next node starts only once one of them is confirmed.
func TestARestartMidBatchResumesWithTheSlotsAsPersisted(t *testing.T) {
	f := newSlotsFixture(t, 6, true, 3)
	r := f.create(t, "six", nil, 0)
	f.tick(t)
	restarted, err := New(f.st, f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.tr.count() != 3 {
		t.Fatalf("calls = %v; the restart sent again or took a fourth slot", f.tr.callList())
	}
	if p := f.phases(t, r.Record.ID); p["n1"] != "observing_recovery" || p["n4"] != "queued" {
		t.Fatalf("phases = %v", p)
	}
	f.confirm("n1")
	if err := restarted.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n2,n3,n4" || f.tr.count() != 4 {
		t.Fatalf("in flight = %v calls = %v; want n1's slot, and only it, given to n4", got, f.tr.callList())
	}
}

// The nodes in flight drain at the same time: each drain runs on the
// goroutine of its own attempt, so neither waits for the other's requests.
func TestNodesInFlightDrainAtTheSameTime(t *testing.T) {
	f := newSlotsFixture(t, 4, true, 2)
	f.servesOn(t, "n1", "a1", 1)
	f.servesOn(t, "n3", "a3", 1)
	f.servesOn(t, "n2", "b2", 2)
	f.servesOn(t, "n4", "b4", 2)
	f.gw.setServed(f.deploymentID(1), true)
	f.gw.setServed(f.deploymentID(2), true)
	r := f.create(t, "two", []string{"n1", "n2"}, 0)
	var together atomic.Bool
	giveUp := time.Now().Add(5 * time.Second)
	f.gw.inflight = func([]string) int {
		items, err := f.st.AgentUpgradeItems(r.Record.ID)
		if err != nil {
			return 1
		}
		draining := 0
		for _, i := range items {
			if i.Phase == "draining" {
				draining++
			}
		}
		if draining == 2 {
			together.Store(true)
		}
		if together.Load() || time.Now().After(giveUp) {
			return 0
		}
		time.Sleep(time.Millisecond)
		return 1
	}
	f.tick(t)
	if !together.Load() {
		t.Fatal("the two drains never ran at the same time")
	}
	if p := f.phases(t, r.Record.ID); p["n1"] != "waiting_registration" || p["n2"] != "waiting_registration" {
		t.Fatalf("phases = %v; want both dispatched after their drains", p)
	}
}

// A single-node upgrade takes a slot from the same pool as a batch: it waits
// for one while the batch's nodes hold them all.
func TestASingleNodeUpgradeSharesTheSlots(t *testing.T) {
	f := newSlotsFixture(t, 3, true, 2)
	f.create(t, "batch", []string{"n1", "n2"}, 0)
	f.tick(t)
	single, err := f.s.UpgradeNode(context.Background(), "n3", "admin")
	if err != nil {
		t.Fatal(err)
	}
	f.tick(t)
	if w := f.waitOf(t, single.Record.ID, "n3"); w == nil || w.Code != WaitSlotsFull {
		t.Fatalf("n3 waits for %+v; want a slot of the shared pool", w)
	}
	if view, err := f.s.Get(context.Background(), single.Record.ID); err != nil || len(view.Slots.Holders) != 2 || view.Slots.Holders[0].NodeUUID != "n1" {
		t.Fatalf("slots = %+v, %v; want the batch's two nodes shown holding them", view.Slots, err)
	}
	f.confirm("n1")
	f.tick(t)
	if i := f.item(t, single.Record.ID, "n3"); !activePhase(i.Phase) {
		t.Fatalf("n3 = %+v; want it dispatched into n1's slot", i)
	}
}

// The deployments the queued and in-flight nodes serve are read once for
// all of them, and not again while nothing changed: no pass with every slot
// held reads them, and a freed slot is scheduled from the last read until an
// instance changes.
func TestSchedulingReadsTheDeploymentsOnlyWhenTheyCanChangeTheChoice(t *testing.T) {
	f := newSlotsFixture(t, 4, true, 2)
	var reads atomic.Int32
	count := func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "DISTINCT instances.deployment_id") {
			reads.Add(1)
		}
	}
	if err := f.st.DB().Callback().Query().After("gorm:query").Register("test:count-sharing", count); err != nil {
		t.Fatal(err)
	}
	if err := f.st.DB().Callback().Row().After("gorm:row").Register("test:count-sharing-rows", count); err != nil {
		t.Fatal(err)
	}
	r := f.create(t, "four", nil, 0)
	f.tick(t)
	if got := reads.Load(); got != 1 {
		t.Fatalf("first pass read the deployments %d time(s); want once", got)
	}
	f.tick(t)
	f.tick(t)
	if got := reads.Load(); got != 1 {
		t.Fatalf("passes with every slot held read the deployments: %d", got)
	}
	f.confirm("n1")
	f.tick(t)
	if got := reads.Load(); got != 1 || !activePhase(f.item(t, r.Record.ID, "n3").Phase) {
		t.Fatalf("reads = %d; want n3 scheduled from the last read", got)
	}
	f.servesOn(t, "n4", "late", 9)
	f.now = f.now.Add(sharingMinAge)
	f.confirm("n2")
	f.tick(t)
	if got := reads.Load(); got != 2 {
		t.Fatalf("reads = %d; want one more after an instance changed", got)
	}
	if i := f.item(t, r.Record.ID, "n4"); !activePhase(i.Phase) {
		t.Fatalf("n4 = %+v", i)
	}
}
