package automation

import (
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// A tick looks at every card; a look between ticks only at the cards the
// last look found, and at none when it found none. A card that comes to
// overlap in between waits for the next tick.
func TestLooksBetweenTicksReadOnlyTheCardsKnownToOverlap(t *testing.T) {
	w := newResidencyWorld()
	const a, b = 1, 2
	w.levels[a], w.levels[b] = pol(yieldpolicy.Idle), pol(yieldpolicy.TimeSlice)
	w.activity[a] = Activity{InFlight: 1, LastRequest: t0}
	e, c := restarted(w, t0)
	e.Tick()
	e.due(c.t)
	if !slices.Equal(w.overlapLooks, []bool{false}) {
		t.Fatalf("looks = %v, want one full look on the tick and none between with nothing known", w.overlapLooks)
	}

	w.awake[a], w.awake[b] = t0.Add(-time.Hour), t0.Add(-time.Minute)
	w.overlaps = []Overlap{overlapOf(w, a, b)}
	c.t = t0.Add(time.Second)
	e.Tick()
	// Another card comes to overlap between ticks.
	other := overlapOf(w, a, b)
	other.GPU = 1
	w.overlaps = append(w.overlaps, other)
	c.t = c.t.Add(busyPoll)
	e.due(c.t)
	if !slices.Equal(w.overlapLooks, []bool{false, false, true}) {
		t.Fatalf("looks = %v, want full, full, then one narrowed to the known card", w.overlapLooks)
	}
	if len(e.res.overlaps) != 1 || e.res.overlaps[0].GPU != 0 {
		t.Fatalf("known cards = %v, want card 0 alone until the next tick", e.res.overlaps)
	}
	c.t = c.t.Add(time.Second)
	e.Tick()
	if len(e.res.overlaps) != 2 {
		t.Fatalf("known cards = %v, want both once a tick looked", e.res.overlaps)
	}
}

// The overlap's next look stands across a look at the waiters (a nudge or a
// demand), which starts the waiters' own due time afresh.
func TestAnOverlapsDueTimeOutlastsALookAtTheWaiters(t *testing.T) {
	w := newResidencyWorld()
	const a, b = 1, 2
	w.levels[a], w.levels[b] = pol(yieldpolicy.Idle), pol(yieldpolicy.TimeSlice)
	w.activity[a] = Activity{InFlight: 1, LastRequest: t0}
	w.awake[a], w.awake[b] = t0.Add(-time.Hour), t0.Add(-time.Minute)
	w.overlaps = []Overlap{overlapOf(w, a, b)}
	e, c := restarted(w, t0)
	e.Tick()
	if after, ok := e.residencyDue(); !ok || after != busyPoll {
		t.Fatalf("next look in %v (%v), want the busy poll", after, ok)
	}
	c.t = t0.Add(time.Second)
	e.residency(c.t)
	if after, ok := e.residencyDue(); !ok || after != busyPoll-time.Second {
		t.Fatalf("after a look at the waiters: next look in %v (%v), want what was left of the busy poll", after, ok)
	}
}

// A member not serving yet holds the overlap up, but is not marked as a
// holder last seen starting: it is usually the waiter, and only a holder's
// judgement clears that mark. Its turn counts from its instance events.
func TestAnOverlapMemberNotServingYetIsNotMarkedStarting(t *testing.T) {
	for _, field := range []string{"starting", "waking"} {
		t.Run(field, func(t *testing.T) {
			w := newResidencyWorld()
			const a, b = 1, 2
			w.levels[a], w.levels[b] = pol(yieldpolicy.Anytime), pol(yieldpolicy.Idle)
			o := overlapOf(w, a, b)
			if field == "starting" {
				o.Holders[1].Starting = true
			} else {
				o.Holders[1].Waking = true
			}
			w.overlaps = []Overlap{o}
			e, _ := restarted(w, t0)
			e.Tick()
			if len(e.res.starting) != 0 {
				t.Fatalf("starting = %v, want no mark from the overlap look", e.res.starting)
			}
		})
	}
}
