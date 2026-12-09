package automation

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// refusedForLanding is the error the platform answers a sleep with while a
// wake of the instances is in flight (the app adapter wraps the
// SLEEP_WAKE_IN_FLIGHT product error the same way).
var refusedForLanding = fmt.Errorf("%w: SLEEP_WAKE_IN_FLIGHT", ErrWakeLanding)

func sleepAtNine(start time.Time) Schedule {
	return Schedule{ID: 1, DeploymentID: 7, Action: "sleep", SleepLevel: 2, Weekdays: AllWeekdays, Minute: 21 * 60, Location: shanghai, LastFiredAt: start.Add(-time.Hour)}
}

// A scheduled sleep that falls due while a wake of the deployment is in
// flight is no failure: the occurrence stays due, unclaimed, and each tick
// looks again; once the wake lands, the sleep is carried out for that
// occurrence.
func TestAScheduledSleepWaitsForAWakeToLand(t *testing.T) {
	w := newFakeWorld()
	nine := time.Date(2026, 10, 26, 21, 0, 0, 0, shanghai)
	w.schedules = []Schedule{sleepAtNine(nine)}
	w.landing = map[uint]bool{7: true}
	e, c := newEvaluator(w, nine.Add(time.Minute))
	for _, after := range []time.Duration{time.Minute, 10 * time.Minute, 3 * time.Hour} {
		c.t = nine.Add(after)
		e.Tick()
	}
	if len(w.orders) != 0 || len(w.events) != 0 || !w.fired[1].IsZero() {
		t.Fatalf("while the wake is in flight: orders %v events %v claimed %v", w.orders, w.events, w.fired[1])
	}

	w.landing[7] = false
	c.t = nine.Add(3*time.Hour + time.Minute)
	e.Tick()
	e.Tick()
	if !slices.Equal(w.orders, []string{"sleep 7 L2"}) || !slices.Equal(w.events, []string{"7 AUTO_SLEEP"}) {
		t.Fatalf("once the wake landed: orders %v events %v", w.orders, w.events)
	}
	if w.params[0]["scheduled_at"] != nine.UTC().Format(time.RFC3339) || !w.fired[1].Equal(nine) {
		t.Fatalf("carried out as %v, claimed %v; want the 21:00 occurrence", w.params[0]["scheduled_at"], w.fired[1])
	}
}

// A wake ordered between the look and the claim: the claimed occurrence's
// sleep is refused, which is no failure either. It waits in this term's
// memory and is carried out once the wake lands; a schedule deleted in the
// meantime is dropped.
func TestAScheduledSleepClaimedBeforeAWakeWaitsForIt(t *testing.T) {
	nine := time.Date(2026, 10, 26, 21, 0, 0, 0, shanghai)
	w := newFakeWorld()
	w.schedules = []Schedule{sleepAtNine(nine)}
	w.landing = map[uint]bool{}
	w.sleepErr = refusedForLanding
	e, c := newEvaluator(w, nine.Add(time.Minute))
	e.Tick()
	if !slices.Equal(w.orders, []string{"sleep 7 L2"}) || len(w.events) != 0 || !w.fired[1].Equal(nine) {
		t.Fatalf("refused after the claim: orders %v events %v claimed %v", w.orders, w.events, w.fired[1])
	}

	w.sleepErr = nil
	w.landing[7] = true
	c.t = nine.Add(5 * time.Minute)
	e.Tick()
	if len(w.orders) != 1 {
		t.Fatalf("ordered again while the wake is in flight: %v", w.orders)
	}
	w.landing[7] = false
	c.t = nine.Add(6 * time.Minute)
	e.Tick()
	e.Tick()
	if !slices.Equal(w.orders, []string{"sleep 7 L2", "sleep 7 L2"}) || !slices.Equal(w.events, []string{"7 AUTO_SLEEP"}) {
		t.Fatalf("once the wake landed: orders %v events %v", w.orders, w.events)
	}
	if w.params[0]["scheduled_at"] != nine.UTC().Format(time.RFC3339) {
		t.Fatalf("carried out as %v, want the 21:00 occurrence", w.params[0]["scheduled_at"])
	}

	// Deleted while it waited: dropped, not carried out.
	w = newFakeWorld()
	w.schedules = []Schedule{sleepAtNine(nine)}
	w.sleepErr = refusedForLanding
	e, c = newEvaluator(w, nine.Add(time.Minute))
	e.Tick()
	w.sleepErr, w.schedules = nil, nil
	c.t = nine.Add(2 * time.Minute)
	e.Tick()
	if len(w.orders) != 1 || len(w.events) != 0 || len(e.sleepsAwaiting) != 0 {
		t.Fatalf("a deleted schedule's sleep: orders %v events %v waiting %v", w.orders, w.events, e.sleepsAwaiting)
	}
}

// A wake that outlasts the occurrence's catch-up window gives the sleep up,
// with a coded SCHEDULE_ACTION_SKIPPED - whether the occurrence was still
// unclaimed or claimed and waiting - and never a SCHEDULE_ACTION_FAILED.
func TestAScheduledSleepAWakeOutlastsIsSkippedWithACode(t *testing.T) {
	nine := time.Date(2026, 10, 26, 21, 0, 0, 0, shanghai)
	for name, claimed := range map[string]bool{"unclaimed": false, "claimed": true} {
		t.Run(name, func(t *testing.T) {
			w := newFakeWorld()
			w.schedules = []Schedule{sleepAtNine(nine)}
			w.landing = map[uint]bool{7: !claimed}
			if claimed {
				w.sleepErr = refusedForLanding
			}
			e, c := newEvaluator(w, nine.Add(time.Minute))
			e.Tick()
			w.landing[7] = true
			c.t = nine.Add(DefaultCatchUp - time.Minute)
			e.Tick()
			if len(w.events) != 0 {
				t.Fatalf("within the window: events %v", w.events)
			}
			c.t = nine.Add(DefaultCatchUp + time.Minute)
			e.Tick()
			e.Tick()
			if !slices.Equal(w.events, []string{"7 SCHEDULE_ACTION_SKIPPED"}) {
				t.Fatalf("events %v, want one skip", w.events)
			}
			p := w.params[0]
			if p["reason_code"] != ReasonWakeLanding || p["action"] != "sleep" || p["level"] != 2 || p["schedule_id"] != uint(1) ||
				p["trigger"] != TriggerSchedule || p["scheduled_at"] != nine.UTC().Format(time.RFC3339) {
				t.Fatalf("skip params %v", p)
			}
			want := 0
			if claimed {
				want = 1
			}
			if len(w.orders) != want || !w.fired[1].Equal(nine) {
				t.Fatalf("orders %v claimed %v", w.orders, w.fired[1])
			}
		})
	}
}

// A stale occurrence no wake held back is only marked handled, as before:
// no event.
func TestAStaleScheduledSleepWithNoWakeInFlightIsOnlyMarked(t *testing.T) {
	nine := time.Date(2026, 10, 26, 21, 0, 0, 0, shanghai)
	w := newFakeWorld()
	w.schedules = []Schedule{sleepAtNine(nine)}
	e, _ := newEvaluator(w, nine.Add(DefaultCatchUp+time.Minute))
	e.Tick()
	if len(w.orders) != 0 || len(w.events) != 0 || !w.fired[1].Equal(nine) {
		t.Fatalf("orders %v events %v claimed %v", w.orders, w.events, w.fired[1])
	}
}

// The arbiter meets the same refusal when a holder's wake was ordered after
// its look: no failure is recorded, and the next look puts it to sleep.
func TestAYieldRefusedForAWakeInFlightIsNoFailure(t *testing.T) {
	w := newResidencyWorld()
	w.levels[1], w.levels[2] = pol(yieldpolicy.Idle), pol(yieldpolicy.Anytime)
	w.asleep[1] = true
	w.yieldErr = refusedForLanding
	w.blocking[1] = Blocking{Holders: []Holder{{DeploymentID: 2, Policy: pol(yieldpolicy.Anytime)}}}
	w.waiters = []Waiter{{DeploymentID: 1, Policy: pol(yieldpolicy.Idle), Since: t0}}
	e, c := newResidencyEvaluator(w, t0)
	e.residency(c.t)
	if len(w.yields) != 1 || len(w.eventsFor(2)) != 0 {
		t.Fatalf("yields %v events %v, want one refused yield and no event", w.yields, w.eventsFor(2))
	}
	if _, ok := e.res.preempted[2]; ok {
		t.Fatal("a holder that did not sleep was queued to resume")
	}

	w.yieldErr = nil
	c.t = t0.Add(startingPoll)
	e.residency(c.t)
	if got := w.eventsFor(2); len(got) != 1 || got[0] != "2 AUTO_SLEEP preempt/rank" {
		t.Fatalf("events = %v, want the yield on the next look", got)
	}
}
