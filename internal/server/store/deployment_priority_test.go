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
	changed, err := st.TurnOffDeploymentPriorityScheduling([]uint{ids[1], ids[2], 9999})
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
	for i, want := range []bool{true, false, false, true} {
		dep, err := st.GetDeployment(ids[i])
		if err != nil || dep.PriorityScheduling != want {
			t.Fatalf("deployment %d priority = %v err=%v, want %v", i, dep.PriorityScheduling, err, want)
		}
	}
	// Idempotent: a second run changes nothing and publishes nothing.
	if changed, err := st.TurnOffDeploymentPriorityScheduling([]uint{ids[2]}); err != nil || changed != 0 {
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
}
