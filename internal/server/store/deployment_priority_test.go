package store

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestTurnOffDeploymentPrioritySchedulingWritesOnlyRowsStoredOn(t *testing.T) {
	st := newTestStore(t)
	var ids []uint
	for i, on := range []bool{true, false, true, true} {
		dep, err := st.CreateDeployment(&Deployment{Name: fmt.Sprintf("p%d", i), ServedName: fmt.Sprintf("p%d", i), PriorityScheduling: on})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, dep.ID)
	}
	on, err := st.DeploymentsWithPrioritySchedulingOn()
	if err != nil {
		t.Fatal(err)
	}
	var onIDs []uint
	for _, dep := range on {
		onIDs = append(onIDs, dep.ID)
	}
	if want := []uint{ids[0], ids[2], ids[3]}; !slices.Equal(onIDs, want) {
		t.Fatalf("stored on = %v, want %v", onIDs, want)
	}

	sub := st.Bus.Subscribe(8, "deployment")
	defer sub.Close()
	// One already off, one gone: only the row stored on changes.
	changed, err := st.TurnOffDeploymentPriorityScheduling(map[uint]PriorityOffReason{ids[1]: {Code: "R1"}, ids[2]: {Code: "PRIORITY_SCHEDULING_TARGET_UNVERIFIED", Params: map[string]any{"vendor": "Ascend"}}, 9999: {Code: "R3"}})
	if err != nil || changed != 1 {
		t.Fatalf("changed = %d err=%v, want 1", changed, err)
	}
	select {
	case ev := <-sub.C():
		if ev.Reason != DeploymentChangePriorityScheduling || ev.Key != uintKey(ids[2]) {
			t.Fatalf("event = %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("no event after the commit")
	}
	// The row turned off says why on its timeline; the others carry nothing.
	for i, id := range ids {
		events, err := st.DeploymentEventsByCode(id, []string{EventDeploymentPrioritySchedulingOff}, 10)
		if err != nil {
			t.Fatal(err)
		}
		if i != 2 {
			if len(events) != 0 {
				t.Fatalf("deployment %d has %d priority events", i, len(events))
			}
			continue
		}
		if len(events) != 1 || events[0].Kind != EventKindLifecycle || events[0].Data != `{"reason":"PRIORITY_SCHEDULING_TARGET_UNVERIFIED","reason_params":{"vendor":"Ascend"}}` {
			t.Fatalf("events = %+v, want one lifecycle event with the reason", events)
		}
	}
	for i, want := range []bool{true, false, false, true} {
		dep, err := st.GetDeployment(ids[i])
		if err != nil || dep.PriorityScheduling != want {
			t.Fatalf("deployment %d priority = %v err=%v, want %v", i, dep.PriorityScheduling, err, want)
		}
	}
	// Idempotent: a second run changes nothing and publishes nothing.
	if changed, err := st.TurnOffDeploymentPriorityScheduling(map[uint]PriorityOffReason{ids[2]: {Code: "PRIORITY_SCHEDULING_TARGET_UNVERIFIED"}}); err != nil || changed != 0 {
		t.Fatalf("rerun changed = %d err=%v", changed, err)
	}
	select {
	case ev := <-sub.C():
		t.Fatalf("rerun published %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
	if changed, err := st.TurnOffDeploymentPriorityScheduling(nil); err != nil || changed != 0 {
		t.Fatalf("no ids: changed = %d err=%v", changed, err)
	}
	if events, _ := st.DeploymentEventsByCode(ids[2], []string{EventDeploymentPrioritySchedulingOff}, 10); len(events) != 1 {
		t.Fatalf("a rerun wrote %d events, want the first one only", len(events))
	}
}
