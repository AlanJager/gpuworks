package app

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The reason a scheduled sleep given up for a wake in flight records is the
// code of the refusal it kept meeting.
func TestTheWakeLandingReasonIsTheRefusalsCode(t *testing.T) {
	if automation.ReasonWakeLanding != messages.ErrorSleepWakeInFlight {
		t.Fatalf("automation.ReasonWakeLanding = %q, messages.ErrorSleepWakeInFlight = %q", automation.ReasonWakeLanding, messages.ErrorSleepWakeInFlight)
	}
}

// While the instance's wake has not landed (ordered awake, its engine still
// reporting L2), the adapters say so and refuse a sleep as
// automation.ErrWakeLanding, keeping the code, and change nothing; once the
// wake lands they sleep it.
func TestTheAdaptersReadAWakeInFlight(t *testing.T) {
	adapter, st, dep := automationFixture(t)
	residency := &residencyAdapter{store: st, orders: adapter.orders}
	if adapter.WakeLanding(dep.ID) {
		t.Fatal("an awake instance reads as waking")
	}
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "auto-1", State: proto.InstRunning, SleepLevel: 2}); err != nil {
		t.Fatal(err)
	}
	if !adapter.WakeLanding(dep.ID) {
		t.Fatal("an instance ordered awake and still reporting L2 does not read as waking")
	}

	for name, sleep := range map[string]func() error{
		"schedule": func() error { _, err := adapter.Sleep(dep.ID, 2, true); return err },
		"yield":    func() error { _, err := residency.Yield(dep.ID, []string{"auto-1"}, false); return err },
	} {
		err := sleep()
		if !errors.Is(err, automation.ErrWakeLanding) {
			t.Fatalf("%s: err = %v, want automation.ErrWakeLanding", name, err)
		}
		var product *messages.ProductError
		if !errors.As(err, &product) || product.Code() != messages.ErrorSleepWakeInFlight {
			t.Fatalf("%s: err = %v, want the SLEEP_WAKE_IN_FLIGHT code kept", name, err)
		}
		if got := intentOf(t, st, "auto-1"); got != 0 {
			t.Fatalf("%s: a refused sleep wrote intent %d", name, got)
		}
	}

	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "auto-1", State: proto.InstRunning, SleepLevel: 0}); err != nil {
		t.Fatal(err)
	}
	if adapter.WakeLanding(dep.ID) {
		t.Fatal("a landed wake still reads as waking")
	}
	if _, err := adapter.Sleep(dep.ID, 2, true); err != nil || intentOf(t, st, "auto-1") != 2 {
		t.Fatalf("after the wake landed: err %v intent %d", err, intentOf(t, st, "auto-1"))
	}
}
