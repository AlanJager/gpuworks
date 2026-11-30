package agentupgrade

import (
	"context"
	"errors"
	"fmt"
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

// pastFirstNode dispatches the batch's first node alone and confirms it, so
// the batch opens to its full share of the slots.
func (f *fixture) pastFirstNode(t *testing.T, runID uint, first string) {
	t.Helper()
	f.tick(t)
	if got := f.inFlight(t, runID); strings.Join(got, ",") != first {
		t.Fatalf("in flight = %v; want %s alone, the batch's first node", got, first)
	}
	f.confirm(first)
	f.tick(t)
}

// A batch upgrades its first node alone; once that node is on the target, it
// takes the slots: five nodes, three slots — one in flight, then three, the
// others waiting for a slot and saying so, and a confirmed node's slot going
// to the next one in the queue's order.
func TestABatchGoesWideOnlyAfterItsFirstNodeSucceeded(t *testing.T) {
	f := newSlotsFixture(t, 5, true, 3)
	r := f.create(t, "five", nil, 0)
	f.tick(t)
	if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n1" || f.tr.count() != 1 {
		t.Fatalf("in flight = %v calls = %v; want the first node alone", got, f.tr.callList())
	}
	if w := f.waitOf(t, r.Record.ID, "n2"); w == nil || w.Code != WaitFirstNode || w.NodeUUID != "n1" || w.Name != "n1" || w.RunID != r.Record.ID {
		t.Fatalf("n2 waits for %+v; want the batch's first node", w)
	}
	f.tick(t)
	if f.tr.count() != 1 {
		t.Fatalf("calls = %v; a second node started before the first succeeded", f.tr.callList())
	}
	f.confirm("n1")
	f.tick(t)
	if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n2,n3,n4" {
		t.Fatalf("in flight = %v; want three once the first node succeeded", got)
	}
	if w := f.waitOf(t, r.Record.ID, "n5"); w == nil || w.Code != WaitSlotsFull {
		t.Fatalf("n5 waits for %+v; want a free slot", w)
	}
	view, err := f.s.Get(context.Background(), r.Record.ID)
	if err != nil || view.Slots.Limit != 3 || len(view.Slots.Holders) != 3 || view.Slots.Holders[0].NodeUUID != "n2" || view.Slots.Holders[0].Phase != "waiting_registration" {
		t.Fatalf("slots = %+v, %v; want the three holders", view.Slots, err)
	}
	f.tick(t)
	if f.tr.count() != 4 {
		t.Fatalf("a pass with every slot held dispatched: %v", f.tr.callList())
	}
	f.confirm("n3")
	f.tick(t)
	if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n2,n4,n5" {
		t.Fatalf("in flight = %v; want n3's slot given to n5", got)
	}
	for _, n := range []string{"n2", "n4", "n5"} {
		f.confirm(n)
	}
	f.tick(t)
	for n, phase := range f.phases(t, r.Record.ID) {
		if phase != "succeeded" {
			t.Fatalf("%s = %s; want every node upgraded", n, phase)
		}
	}
}

// A first node that does not end on the target leaves the batch on one node
// at a time: one whose outcome is unknown holds the batch's only slot for the
// hold, and the next node is the next first node; one that failed hands it to
// the next node at once. A later sighting on the target opens the batch.
func TestABatchWhoseFirstNodeDidNotSucceedStaysOnOneNode(t *testing.T) {
	unconfirmedFirst := func(t *testing.T) (*fixture, uint) {
		f := newSlotsFixture(t, 5, true, 3)
		r := f.create(t, "five", nil, 0)
		f.tick(t)
		f.now = f.now.Add(3 * time.Minute)
		f.tick(t)
		if i := f.item(t, r.Record.ID, "n1"); i.Phase != "unconfirmed" {
			t.Fatalf("n1 = %+v; want it unconfirmed", i)
		}
		if got := f.inFlight(t, r.Record.ID); len(got) != 0 {
			t.Fatalf("in flight = %v; want nothing beside the unconfirmed first node", got)
		}
		if w := f.waitOf(t, r.Record.ID, "n2"); w == nil || w.Code != WaitFirstNode || w.NodeUUID != "n1" {
			t.Fatalf("n2 waits for %+v; want the unconfirmed first node", w)
		}
		return f, r.Record.ID
	}
	t.Run("unconfirmed", func(t *testing.T) {
		f, run := unconfirmedFirst(t)
		// The node stays on its old version past the hold: settled as not
		// having taken effect, which is no success, so the next node goes alone.
		f.now = f.now.Add(f.s.cfg.UnconfirmedHold + time.Second)
		f.tick(t)
		if i := f.item(t, run, "n1"); i.VerificationCode != ReasonStillOnOldVersion {
			t.Fatalf("n1 = %+v", i)
		}
		f.tick(t)
		if got := f.inFlight(t, run); strings.Join(got, ",") != "n2" {
			t.Fatalf("in flight = %v; want the next node alone once the hold ended", got)
		}
	})
	t.Run("seen on the target later", func(t *testing.T) {
		f, run := unconfirmedFirst(t)
		f.tr.set("n1", Connection{SessionID: "late-n1", Version: "target", Ready: true, Caps: []string{proto.CapUpgradePush}})
		f.tick(t)
		// Settled on the target, n1 holds nothing and the batch is open.
		if got := f.inFlight(t, run); strings.Join(got, ",") != "n2,n3,n4" {
			t.Fatalf("in flight = %v; want the batch open once n1 was seen on the target", got)
		}
	})
	t.Run("failed", func(t *testing.T) {
		f := newSlotsFixture(t, 5, true, 3)
		r := f.create(t, "five", nil, 0)
		f.tr.mu.Lock()
		f.tr.failFor = map[string]error{"n1": &RejectedError{Detail: "the agent refused the binary"}}
		f.tr.mu.Unlock()
		f.tick(t)
		if i := f.item(t, r.Record.ID, "n1"); i.Phase != "failed" {
			t.Fatalf("n1 = %+v; want it failed", i)
		}
		f.tick(t)
		if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n2" {
			t.Fatalf("in flight = %v; want the next node alone after a failed first node", got)
		}
		if f.tr.count() != 2 {
			t.Fatalf("calls = %v", f.tr.callList())
		}
	})
}

// Nodes that serve one deployment — replicas spread over nodes, the ranks of
// a multi-node group, the role units of a PD deployment, or the nodes a
// stopped multi-node deployment is stored on without an instance — are never
// in flight together, so the upgrade never takes all of a deployment down;
// an unrelated node goes meanwhile, and the waiting node goes once its
// sibling is confirmed.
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
	setups := map[string]func(t *testing.T, f *fixture){
		"stored nodes without instances": func(t *testing.T, f *fixture) {
			n2, err := f.st.NodeByUUID("n2")
			if err != nil {
				t.Fatal(err)
			}
			n3, err := f.st.NodeByUUID("n3")
			if err != nil {
				t.Fatal(err)
			}
			model, err := f.st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/stopped", Revision: "main", Name: "stopped"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.st.CreateDeployment(&store.Deployment{ModelID: model.ID, NodeID: n2.ID, NodeIDs: fmt.Sprintf("[%d,%d]", n2.ID, n3.ID), NNodes: 2, ServedName: "stopped", Engine: "vllm", State: "stopped"}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, shape := range shapes {
		setups[name] = func(t *testing.T, f *fixture) {
			f.instanceOn(t, "n2", "a", 7, shape)
			f.instanceOn(t, "n3", "b", 7, shape)
		}
	}
	for name, setup := range setups {
		t.Run(name, func(t *testing.T) {
			f := newSlotsFixture(t, 4, true, 3)
			setup(t, f)
			r := f.create(t, "shared", nil, 0)
			f.pastFirstNode(t, r.Record.ID, "n1")
			if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n2,n4" {
				t.Fatalf("in flight = %v; want n2 and the unrelated n4, not n3", got)
			}
			if w := f.waitOf(t, r.Record.ID, "n3"); w == nil || w.Code != WaitConflictsWith || w.NodeUUID != "n2" || w.Name != "n2" || w.RunID != r.Record.ID {
				t.Fatalf("n3 waits for %+v; want n2, which serves its deployment", w)
			}
			f.confirm("n4")
			f.tick(t)
			if p := f.phases(t, r.Record.ID); p["n3"] != "queued" {
				t.Fatalf("n3 = %s with n2 still in flight; want it queued", p["n3"])
			}
			f.confirm("n2")
			f.tick(t)
			if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n3" {
				t.Fatalf("in flight = %v; want n3 once n2 was confirmed", got)
			}
		})
	}
}

// Once a batch is open, one node whose outcome stays unknown holds its own
// slot for the hold, not the batch: the other slots go on to the next nodes.
func TestAnUnconfirmedAttemptHoldsOnlyItsOwnSlot(t *testing.T) {
	f := newSlotsFixture(t, 5, true, 2)
	r := f.create(t, "five", nil, 0)
	f.pastFirstNode(t, r.Record.ID, "n1")
	f.confirm("n3")
	f.tick(t)
	if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n2,n4" {
		t.Fatalf("in flight = %v", got)
	}
	// n2 never comes back. Its deadline passes with n4's still ahead.
	f.now = f.now.Add(90 * time.Second)
	if _, err := f.st.UpdateAgentUpgradeItem(f.item(t, r.Record.ID, "n4").ID, []string{"waiting_registration"}, map[string]any{"deadline_at": f.now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	f.tick(t)
	if i := f.item(t, r.Record.ID, "n2"); i.Phase != "unconfirmed" {
		t.Fatalf("n2 = %+v; want it unconfirmed", i)
	}
	if w := f.waitOf(t, r.Record.ID, "n5"); w == nil || w.Code != WaitSlotsFull {
		t.Fatalf("n5 waits for %+v; want a slot: n2 still holds its own", w)
	}
	f.confirm("n4")
	f.tick(t)
	if i := f.item(t, r.Record.ID, "n5"); !activePhase(i.Phase) {
		t.Fatalf("n5 = %+v; want it dispatched beside the unconfirmed n2", i)
	}
	if run, err := f.st.AgentUpgradeRun(r.Record.ID); err != nil || run.PauseReason != "" {
		t.Fatalf("run = %+v, %v; one unknown outcome must not pause the batch", run, err)
	}
}

// A node that went offline before its dispatch is skipped and gives its slot
// to the next node in the same pass; a node whose transfer breaks holds its
// own slot while its outcome is observed, and the others go on.
func TestFailuresOfOneNodeDoNotIdleTheOtherSlots(t *testing.T) {
	f := newSlotsFixture(t, 5, true, 2)
	r := f.create(t, "five", nil, 0)
	f.tick(t)
	f.confirm("n1")
	f.tr.mu.Lock()
	delete(f.tr.connections, "n2")
	f.tr.failFor = map[string]error{"n3": errors.New("data lane reset")}
	f.tr.mu.Unlock()
	f.tick(t)
	p := f.phases(t, r.Record.ID)
	if p["n2"] != "skipped" || p["n3"] != "observing_recovery" || p["n4"] != "waiting_registration" || p["n5"] != "queued" {
		t.Fatalf("phases = %v; want n2 skipped, n3 observed after its broken transfer, n4 dispatched", p)
	}
	if i := f.item(t, r.Record.ID, "n3"); i.Reason != "transport_uncertain" {
		t.Fatalf("n3 = %+v", i)
	}
	f.confirm("n4")
	f.tick(t)
	if i := f.item(t, r.Record.ID, "n5"); !activePhase(i.Phase) {
		t.Fatalf("n5 = %+v; want it dispatched", i)
	}
}

// A restart in the middle of a batch keeps the slots as they were persisted:
// the attempts it finds in flight are observed, not sent again, and hold
// their slots; the next node starts only once one of them is confirmed. The
// batch stays open: its first node's success is persisted.
func TestARestartMidBatchResumesWithTheSlotsAsPersisted(t *testing.T) {
	f := newSlotsFixture(t, 6, true, 3)
	r := f.create(t, "six", nil, 0)
	f.pastFirstNode(t, r.Record.ID, "n1")
	restarted, err := New(f.st, f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.tr.count() != 4 {
		t.Fatalf("calls = %v; the restart sent again or took a fourth slot", f.tr.callList())
	}
	if p := f.phases(t, r.Record.ID); p["n2"] != "observing_recovery" || p["n5"] != "queued" {
		t.Fatalf("phases = %v", p)
	}
	f.confirm("n2")
	if err := restarted.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n3,n4,n5" || f.tr.count() != 5 {
		t.Fatalf("in flight = %v calls = %v; want n2's slot, and only it, given to n5", got, f.tr.callList())
	}
}

// The nodes in flight drain at the same time: each drain runs on the
// goroutine of its own attempt, so neither waits for the other's requests.
func TestNodesInFlightDrainAtTheSameTime(t *testing.T) {
	f := newSlotsFixture(t, 5, true, 2)
	f.servesOn(t, "n2", "a2", 1)
	f.servesOn(t, "n4", "a4", 1)
	f.servesOn(t, "n3", "b3", 2)
	f.servesOn(t, "n5", "b5", 2)
	f.gw.setServed(f.deploymentID(1), true)
	f.gw.setServed(f.deploymentID(2), true)
	r := f.create(t, "three", []string{"n1", "n2", "n3"}, 0)
	f.tick(t)
	f.confirm("n1")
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
	if p := f.phases(t, r.Record.ID); p["n2"] != "waiting_registration" || p["n3"] != "waiting_registration" {
		t.Fatalf("phases = %v; want both dispatched after their drains", p)
	}
}

// A single-node upgrade takes a slot from the same pool as a batch: it waits
// for one while the batch's nodes hold them all.
func TestASingleNodeUpgradeSharesTheSlots(t *testing.T) {
	f := newSlotsFixture(t, 4, true, 2)
	batch := f.create(t, "batch", []string{"n1", "n2", "n3"}, 0)
	f.pastFirstNode(t, batch.Record.ID, "n1")
	single, err := f.s.UpgradeNode(context.Background(), "n4", "admin")
	if err != nil {
		t.Fatal(err)
	}
	f.tick(t)
	if w := f.waitOf(t, single.Record.ID, "n4"); w == nil || w.Code != WaitSlotsFull {
		t.Fatalf("n4 waits for %+v; want a slot of the shared pool", w)
	}
	if view, err := f.s.Get(context.Background(), single.Record.ID); err != nil || len(view.Slots.Holders) != 2 || view.Slots.Holders[0].NodeUUID != "n2" {
		t.Fatalf("slots = %+v, %v; want the batch's two nodes shown holding them", view.Slots, err)
	}
	f.confirm("n2")
	f.tick(t)
	if i := f.item(t, single.Record.ID, "n4"); !activePhase(i.Phase) {
		t.Fatalf("n4 = %+v; want it dispatched into n2's slot", i)
	}
}

// The deployments the queued and in-flight nodes serve are read once for
// all of them, and not again within sharingMaxAge: no pass with every slot
// held reads them, and a freed slot is scheduled from the last read while it
// is young.
func TestSchedulingReadsTheDeploymentsOnlyWhenTheyCanChangeTheChoice(t *testing.T) {
	f := newSlotsFixture(t, 5, true, 2)
	reads := f.countSharingReads(t)
	r := f.create(t, "five", nil, 0)
	f.tick(t)
	if got := reads.Load(); got != 1 {
		t.Fatalf("first pass read the deployments %d time(s); want once", got)
	}
	f.confirm("n1")
	f.tick(t)
	f.tick(t)
	f.tick(t)
	if got := reads.Load(); got != 1 || strings.Join(f.inFlight(t, r.Record.ID), ",") != "n2,n3" {
		t.Fatalf("reads = %d in flight = %v; want the batch opened from the last read", got, f.inFlight(t, r.Record.ID))
	}
	f.confirm("n2")
	f.tick(t)
	if got := reads.Load(); got != 1 || !activePhase(f.item(t, r.Record.ID, "n4").Phase) {
		t.Fatalf("reads = %d; want n4 scheduled from the last read", got)
	}
	f.now = f.now.Add(sharingMaxAge)
	f.confirm("n3")
	f.tick(t)
	if got := reads.Load(); got != 2 {
		t.Fatalf("reads = %d; want one more once the read is %v old", got, sharingMaxAge)
	}
}

// An instance row that reaches the database without an instance event — a
// node deletion's cleanup, another database connection — is still seen
// within sharingMaxAge: nothing trusts the bus to say the conflicts did not
// change, however long it has been quiet.
func TestAConflictWrittenWithoutABusEventIsSeenWithinTheReadAge(t *testing.T) {
	f := newSlotsFixture(t, 4, true, 3)
	r := f.create(t, "four", nil, 0)
	f.pastFirstNode(t, r.Record.ID, "n1")
	if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n2,n3,n4" {
		t.Fatalf("in flight = %v", got)
	}
	reads := f.countSharingReads(t)
	// A deployment comes to serve on n2 and on n3, written straight to the
	// tables: no bus event, no generation change.
	instanceGen, deploymentGen := f.st.Bus.Generation("instance"), f.st.Bus.Generation("deployment")
	n2, _ := f.st.NodeByUUID("n2")
	n3, _ := f.st.NodeByUUID("n3")
	model := store.Model{Source: "huggingface", SourceID: "org/quiet", Revision: "main", Name: "quiet"}
	if err := f.st.DB().Create(&model).Error; err != nil {
		t.Fatal(err)
	}
	dep := store.Deployment{ModelID: model.ID, NodeID: n2.ID, ServedName: "quiet", Engine: "vllm", State: "active"}
	if err := f.st.DB().Create(&dep).Error; err != nil {
		t.Fatal(err)
	}
	for uuid, node := range map[string]uint{"quiet-2": n2.ID, "quiet-3": n3.ID} {
		if err := f.st.DB().Create(&store.Instance{UUID: uuid, DeploymentID: dep.ID, NodeID: node, State: proto.InstRunning}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if f.st.Bus.Generation("instance") != instanceGen || f.st.Bus.Generation("deployment") != deploymentGen {
		t.Fatal("the fixture's write moved a bus generation; it must reach the tables only")
	}
	// The batch's second round: n2 and n4 go back to the queue as if they
	// were still to do (a continued batch), n3 still in flight.
	for _, n := range []string{"n2", "n4"} {
		if _, err := f.st.UpdateAgentUpgradeItem(f.item(t, r.Record.ID, n).ID, []string{"waiting_registration"}, map[string]any{"phase": "queued", "started_at": nil, "deadline_at": nil, "baseline_session_id": ""}); err != nil {
			t.Fatal(err)
		}
	}
	f.now = f.now.Add(sharingMaxAge)
	f.tick(t)
	if got := reads.Load(); got != 1 {
		t.Fatalf("reads = %d; want the conflicts read again once the last read was %v old, with the bus quiet", got, sharingMaxAge)
	}
	if got := f.inFlight(t, r.Record.ID); strings.Join(got, ",") != "n3,n4" {
		t.Fatalf("in flight = %v; want n2 held back by n3, which it now serves a deployment with", got)
	}
	if w := f.waitOf(t, r.Record.ID, "n2"); w == nil || w.Code != WaitConflictsWith || w.NodeUUID != "n3" {
		t.Fatalf("n2 waits for %+v; want n3", w)
	}
}

// countSharingReads counts the store's reads of where deployments run.
func (f *fixture) countSharingReads(t *testing.T) *atomic.Int32 {
	t.Helper()
	var reads atomic.Int32
	count := func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "UNION SELECT id, node_id FROM deployments") {
			reads.Add(1)
		}
	}
	name := fmt.Sprintf("test:count-sharing-%p", &reads)
	if err := f.st.DB().Callback().Query().After("gorm:query").Register(name, count); err != nil {
		t.Fatal(err)
	}
	if err := f.st.DB().Callback().Row().After("gorm:row").Register(name+"-rows", count); err != nil {
		t.Fatal(err)
	}
	return &reads
}
