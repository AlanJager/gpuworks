package agentupgrade

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A server upgrade waits for a queue that will still dispatch, as the batch
// code; with no such queue, for every upgrade that holds a slot, naming the
// one whose slot is released last and the longest it can take: in flight,
// its deadline and the hold; draining with no deadline yet, the drain limit,
// the transfer, the confirmation and the hold from its start; unknown, the
// hold from when it became so (ADR 0090, consequences).
func TestServerUpgradeWaitsForTheHolderReleasedLast(t *testing.T) {
	f := newSlotsFixture(t, 4, true, 4)
	r := f.create(t, "four", nil, 0)
	base := f.now
	set := func(uuid string, values map[string]any) {
		t.Helper()
		if _, err := f.st.UpdateAgentUpgradeItem(f.item(t, r.Record.ID, uuid).ID, []string{"queued"}, values); err != nil {
			t.Fatal(err)
		}
	}
	refusal := func() (string, uint, int, int, int) {
		t.Helper()
		_, err := f.s.BeginServerUpgrade()
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("server upgrade = %v; want it refused", err)
		}
		node, run, queued, minutes, count, ok := e.ServerUpgradeWait()
		if !ok {
			t.Fatalf("refusal %v names no wait", err)
		}
		return node, run, queued, minutes, count
	}
	// A queue that will still dispatch: the batch code's wait.
	if _, _, queued, _, _ := refusal(); queued != 4 {
		t.Fatalf("queued = %d; want the batch's 4 queued nodes", queued)
	}
	set("n1", map[string]any{"phase": "waiting_registration", "started_at": base, "deadline_at": base.Add(10 * time.Minute)})
	set("n2", map[string]any{"phase": "draining", "started_at": base})
	set("n3", map[string]any{"phase": "unconfirmed", "started_at": base, "finished_at": base})
	if err := f.st.StopAgentUpgrade(testAudit, r.Record.ID, base, "admin"); err != nil {
		t.Fatal(err)
	}
	if i := f.item(t, r.Record.ID, "n2"); i.Phase != "cancelled" {
		t.Fatalf("n2 = %+v; a stop cancels a drain", i)
	}
	// The stop cancelled the drain; put one back, with no deadline, beside
	// the in-flight and the unknown one.
	if err := f.st.DB().Exec("UPDATE agent_upgrade_items SET phase = 'draining', started_at = ?, finished_at = NULL WHERE id = ?", base, f.item(t, r.Record.ID, "n2").ID).Error; err != nil {
		t.Fatal(err)
	}
	node, _, queued, minutes, count := refusal()
	// in flight: 10m + 5m; draining: 1m drain + 1m + 1m + 5m; unknown: 5m.
	if queued != 0 || count != 3 || node != "n1" || minutes != 15 {
		t.Fatalf("wait = node %s, %d min, %d holders, %d queued; want n1, 15 min, 3, none", node, minutes, count, queued)
	}
	f.s.cfg.DrainTimeout = 20 * time.Minute
	if node, _, _, minutes, _ := refusal(); node != "n2" || minutes != 27 {
		t.Fatalf("wait = node %s, %d min; want the draining n2 with its drain limit, 27 min", node, minutes)
	}
}

// The batch object gives the platform's slots: N and how many are held. A
// queued node of a running batch says what it waits for; a node of a
// paused batch, and a node in any other stage, says nothing (decision 8).
func TestTheViewsGiveSlotsAndWaits(t *testing.T) {
	f := newSlotsFixture(t, 3, true, 2)
	r := f.create(t, "three", nil, 0)
	f.tick(t)
	view, err := f.s.Get(context.Background(), r.Record.ID)
	if err != nil || view.Slots != (Slots{Limit: 2, InUse: 1}) {
		t.Fatalf("slots = %+v, %v; want 2 with 1 held", view.Slots, err)
	}
	page, err := f.s.List(context.Background(), 1, 20)
	if err != nil || len(page.Items) != 1 || page.Items[0].Slots != (Slots{Limit: 2, InUse: 1}) {
		t.Fatalf("list = %+v, %v", page.Items, err)
	}
	items, err := f.s.Items(context.Background(), r.Record.ID, 1, 20, "")
	if err != nil {
		t.Fatal(err)
	}
	waits := map[string]*Wait{}
	for _, i := range items.Items {
		waits[i.Record.NodeUUID] = i.Wait
	}
	if waits["n1"] != nil || waits["n2"] == nil || waits["n2"].Code != WaitFirstNode || waits["n3"] == nil {
		t.Fatalf("waits = %+v; want n2 and n3 waiting for n1, n1 none", waits)
	}
	if err := f.st.PauseAgentUpgrade(r.Record.ID, "artifact_unavailable"); err != nil {
		t.Fatal(err)
	}
	items, err = f.s.Items(context.Background(), r.Record.ID, 1, 20, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range items.Items {
		if i.Wait != nil {
			t.Fatalf("%s waits for %+v in a paused batch; want nothing", i.Record.NodeUUID, i.Wait)
		}
	}
}
