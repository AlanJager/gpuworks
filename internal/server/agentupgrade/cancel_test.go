package agentupgrade

import (
	"context"
	"testing"
)

// claimedSince is how many of the batch's nodes left the queue for a slot.
func (f *fixture) claimedSince(t *testing.T, runID uint) int {
	t.Helper()
	n := 0
	for _, p := range f.phases(t, runID) {
		if p != "queued" && p != "succeeded" && p != "skipped" {
			n++
		}
	}
	return n
}

// A pass whose context has ended — leadership lost, the server stopping —
// claims nothing more (ADR 0090 decision 10): the free slots are the next
// leader's to hand out, and no node is sent an upgrade on a context that
// can only fail it into server_stopped and then an unknown outcome, which
// would pause the batch.
func TestACancelledPassClaimsNothing(t *testing.T) {
	f := newSlotsFixture(t, 5, true, 4)
	r := f.create(t, "five", nil, 0)
	f.firstNodeConfirmed(t, r.Record.ID, "n1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.s.reconcile(ctx); err != nil && ctx.Err() == nil {
		t.Fatal(err)
	}
	f.s.attempts.wait()
	if got := f.claimedSince(t, r.Record.ID); got != 0 {
		t.Fatalf("a cancelled pass claimed %d node(s): %v", got, f.phases(t, r.Record.ID))
	}
	if f.tr.count() != 1 {
		t.Fatalf("calls = %v; want only the first node's push", f.tr.callList())
	}
	// The next leader hands the slots out on a live context.
	next, err := f.restart(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.inFlight(t, r.Record.ID); got != "n2,n3,n4,n5" {
		t.Fatalf("in flight = %q; want the next leader to take the four slots", got)
	}
	for _, uuid := range []string{"n2", "n3", "n4", "n5"} {
		if i := f.item(t, r.Record.ID, uuid); i.Reason == "server_stopped" {
			t.Fatalf("%s = %+v; nothing may be sent on the ended context", uuid, i)
		}
	}
}

// A context that ends in the middle of a pass stops it at the next claim:
// the nodes claimed before the cancel go on as usual, none after it is
// claimed.
func TestACancelMidPassStopsAtTheNextClaim(t *testing.T) {
	f := newSlotsFixture(t, 5, true, 4)
	r := f.create(t, "five", nil, 0)
	f.firstNodeConfirmed(t, r.Record.ID, "n1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The second claim's node is read for its drain plan: the cancel lands
	// between the first claim and the second.
	f.tr.mu.Lock()
	f.tr.onConnection = func(uuid string) {
		if uuid == "n3" {
			cancel()
		}
	}
	f.tr.mu.Unlock()
	if err := f.s.reconcile(ctx); err != nil && ctx.Err() == nil {
		t.Fatal(err)
	}
	f.s.attempts.wait()
	if got := f.claimedSince(t, r.Record.ID); got != 1 {
		t.Fatalf("claimed %d node(s) around the cancel: %v; want only n2, claimed before it", got, f.phases(t, r.Record.ID))
	}
	if p := f.phases(t, r.Record.ID); p["n3"] != "queued" || p["n4"] != "queued" || p["n5"] != "queued" {
		t.Fatalf("phases = %v; want the nodes after the cancel left queued", p)
	}
}

// A drain whose context ends is not dispatched, even when the node has no
// request left the moment it looks: it stays draining for the next leader's
// recovery to requeue, and nothing is sent.
func TestACancelledDrainIsNotDispatched(t *testing.T) {
	f := drainFixture(t)
	r := f.create(t, "one", []string{"n1"}, 0)
	ctx, cancel := context.WithCancel(context.Background())
	f.gw.mu.Lock()
	f.gw.inflight = func([]string) int {
		cancel()
		return 0
	}
	f.gw.mu.Unlock()
	if err := f.s.reconcile(ctx); err != nil && ctx.Err() == nil {
		t.Fatal(err)
	}
	f.s.attempts.wait()
	if i := f.item(t, r.Record.ID, "n1"); i.Phase != "draining" {
		t.Fatalf("n1 = %+v; want it left draining for recovery", i)
	}
	if f.tr.count() != 0 || f.gw.avoiding() != 0 {
		t.Fatalf("calls = %v avoiding = %d; want nothing sent and the preference dropped", f.tr.callList(), f.gw.avoiding())
	}
	if _, err := f.restart(f.cfg); err != nil {
		t.Fatal(err)
	}
	if i := f.item(t, r.Record.ID, "n1"); i.Phase != "queued" || i.StartedAt != nil {
		t.Fatalf("n1 after recovery = %+v; want it queued and unclaimed", i)
	}
}
