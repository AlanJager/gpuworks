package planning

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/lifecycle"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// stillWaking makes uuid an instance ordered awake whose engine still
// reports L2, its wake ordered ago (none on the timeline when ago is 0).
func stillWaking(t *testing.T, st *store.Store, dep *store.Deployment, uuid string, ago time.Duration) {
	t.Helper()
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: uuid, State: proto.InstRunning, SleepLevel: 2}); err != nil {
		t.Fatal(err)
	}
	if ago == 0 {
		return
	}
	if err := st.DB().Create(&store.InstanceEvent{DeploymentID: dep.ID, Kind: store.EventKindLifecycle, Code: store.EventWakeOrdered,
		Data: `{"instances":["` + uuid + `"]}`, CreatedAt: time.Now().UTC().Add(-ago)}).Error; err != nil {
		t.Fatal(err)
	}
}

// newSightings is a server's memory of the wakes it saw in flight, as
// lifecycle.Orders keeps it.
func newSightings() WakeSightings { return lifecycle.NewWakeSightings(proto.SleepOrderTimeout) }

// seenWakingFor is a server that has seen uuid's wake in flight for the
// last ago, looking again every few minutes, as a sleep retried by the
// arbiter or a schedule does.
func seenWakingFor(uuid string, ago time.Duration) WakeSightings {
	seen := newSightings()
	now := time.Now()
	for at := now.Add(-ago); at.Before(now); at = at.Add(4 * time.Minute) {
		seen.Sighted(uuid, at)
	}
	return seen
}

func sleepIntentOf(t *testing.T, st *store.Store, uuid string) int {
	t.Helper()
	in, err := st.InstanceByUUID(uuid)
	if err != nil {
		t.Fatal(err)
	}
	return InstanceSleepIntent(in)
}

// wakesNotLanded are the WAKE_NOT_LANDED params on the deployment's
// timeline, as the wire carries them.
func wakesNotLanded(t *testing.T, st *store.Store, dep *store.Deployment) []map[string]any {
	t.Helper()
	rows, err := st.DeploymentEventsByCode(dep.ID, []string{EventWakeNotLanded}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, row := range rows {
		var p map[string]any
		if err := json.Unmarshal([]byte(row.Data), &p); err != nil {
			t.Fatal(err)
		}
		if row.Kind != store.EventKindAutomation {
			t.Fatalf("WAKE_NOT_LANDED kind %q", row.Kind)
		}
		out = append(out, p)
	}
	return out
}

// No sleep is ordered for an instance whose wake has not landed, within
// WakeLandingLimit: the engine's report from before the wake would make it
// read as asleep at once (ADR 0059, 2026-12-09 amendment). With it the only
// one named, every kind of order is refused with SLEEP_WAKE_IN_FLIGHT,
// waited_sec and limit_sec, and writes nothing; once the wake lands the same
// order goes through.
func TestOrderSleepRefusesAnInstanceStillWaking(t *testing.T) {
	st, _, dep := residueFixture(t, 40<<30, "bfloat16")
	stillWaking(t, st, dep, "residue-1", 90*time.Second)
	orders := map[string]SleepOrder{
		"an operator's held sleep of the deployment": {Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true},
		"an operator's sleep of the replica":         {Pref: yieldpolicy.LevelL1, Mode: proto.SleepModeWait, Held: true, Instances: []string{"residue-1"}, Whole: true},
		"a yield naming the instance":                {Pref: yieldpolicy.LevelAuto, Mode: proto.SleepModeAbort, Instances: []string{"residue-1"}, Whole: true},
		"an idle sleep of the sleepers":              {Pref: yieldpolicy.LevelAuto, Mode: proto.SleepModeWait},
	}
	seen := newSightings()
	for name, order := range orders {
		order.Sightings = seen
		orders[name] = order
		ordered, refusal, err := OrderSleep(st, dep, order, nil)
		if err != nil || refusal == nil || refusal.Code != messages.ErrorSleepWakeInFlight || ordered.Level != 0 {
			t.Fatalf("%s: ordered %+v refusal %+v err %v", name, ordered, refusal, err)
		}
		if got, ok := refusal.Params["instances"].([]string); !ok || !slices.Equal(got, []string{"residue-1"}) {
			t.Fatalf("%s: instances %#v", name, refusal.Params["instances"])
		}
		if waited, ok := refusal.Params["waited_sec"].(int); !ok || waited < 90 || waited > 120 {
			t.Fatalf("%s: waited_sec %#v, want the 90 s since the wake was ordered", name, refusal.Params["waited_sec"])
		}
		if refusal.Params["limit_sec"] != int(WakeLandingLimit/time.Second) {
			t.Fatalf("%s: limit_sec %#v", name, refusal.Params["limit_sec"])
		}
		if got := sleepIntentOf(t, st, "residue-1"); got != 0 {
			t.Fatalf("%s: a refused order wrote intent %d", name, got)
		}
	}
	var product *messages.ProductError
	_, refusal, _ := OrderSleep(st, dep, orders["an idle sleep of the sleepers"], nil)
	if !errors.As(refusal.Err(), &product) || product.Code() != messages.ErrorSleepWakeInFlight {
		t.Fatalf("refusal as an error = %v", refusal.Err())
	}

	// The wake lands: the same order goes through, and nothing failed.
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "residue-1", State: proto.InstRunning, SleepLevel: 0}); err != nil {
		t.Fatal(err)
	}
	ordered, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true, Sightings: seen}, nil)
	if err != nil || refusal != nil || ordered.Level != proto.SleepLevelL2 || sleepIntentOf(t, st, "residue-1") != proto.SleepLevelL2 {
		t.Fatalf("after the wake landed: %+v refusal %+v err %v intent %d", ordered, refusal, err, sleepIntentOf(t, st, "residue-1"))
	}
	if got := wakesNotLanded(t, st, dep); len(got) != 0 {
		t.Fatalf("WAKE_NOT_LANDED %v for a wake that landed", got)
	}
}

// A wake not landed within WakeLandingLimit of the later of its order and
// the server's first sighting of it in flight has failed: it holds nothing
// back, so the sleep goes ahead, and WAKE_NOT_LANDED is recorded once - with
// waited_sec when the timeline says when the wake was ordered, without it
// when no order is on the timeline (one older than the lookback, or written
// before the order and its entry went together).
func TestOrderSleepGoesAheadOverAWakeNotLandedWithinTheLimit(t *testing.T) {
	for name, ago := range map[string]time.Duration{"past the limit": WakeLandingLimit + time.Minute, "no order on the timeline": 0} {
		t.Run(name, func(t *testing.T) {
			st, _, dep := residueFixture(t, 40<<30, "bfloat16")
			stillWaking(t, st, dep, "residue-1", ago)
			seen := seenWakingFor("residue-1", WakeLandingLimit+time.Minute)
			ordered, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelAuto, Mode: proto.SleepModeAbort, Instances: []string{"residue-1"}, Whole: true, Sightings: seen}, nil)
			if err != nil || refusal != nil || len(ordered.HeldBack) != 0 || ordered.Level == 0 || sleepIntentOf(t, st, "residue-1") != ordered.Level {
				t.Fatalf("ordered %+v refusal %+v err %v intent %d", ordered, refusal, err, sleepIntentOf(t, st, "residue-1"))
			}
			got := wakesNotLanded(t, st, dep)
			if len(got) != 1 {
				t.Fatalf("WAKE_NOT_LANDED = %v, want one", got)
			}
			p := got[0]
			if !slices.Equal(anyStrings(p["instances"]), []string{"residue-1"}) || p["limit_sec"] != float64(WakeLandingLimit/time.Second) {
				t.Fatalf("WAKE_NOT_LANDED params %v", p)
			}
			waited, known := p["waited_sec"].(float64)
			if (ago != 0) != known || (known && (waited < float64(ago/time.Second) || waited > float64((ago+time.Minute)/time.Second))) {
				t.Fatalf("waited_sec %v (%v), want it only from a wake order on the timeline", p["waited_sec"], known)
			}
			// Asleep now: a later order has no failed wake to record.
			if _, _, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true, Sightings: seen}, nil); err != nil {
				t.Fatal(err)
			}
			if got := wakesNotLanded(t, st, dep); len(got) != 1 {
				t.Fatalf("WAKE_NOT_LANDED recorded again: %v", got)
			}
		})
	}
}

// Missing evidence is never read as the limit having passed: a server that
// has just begun to see a wake in flight holds the instance back for the
// limit from then, whether the timeline names no order (the entry was lost:
// a term ended, or a write failed, between the order and its entry, before
// the two were written together) or an order older than the limit (a server
// that took over). Once it has seen the wake in flight for the limit, the
// sleep goes ahead with one WAKE_NOT_LANDED. Asked without the server's
// sightings, the guard fails rather than guess.
func TestOrderSleepCountsTheLimitFromTheLaterOfTheOrderAndTheFirstSighting(t *testing.T) {
	for name, ago := range map[string]time.Duration{"no order on the timeline": 0, "an order past the limit": WakeLandingLimit + time.Minute} {
		t.Run(name, func(t *testing.T) {
			st, _, dep := residueFixture(t, 40<<30, "bfloat16")
			stillWaking(t, st, dep, "residue-1", ago)
			order := SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true, Sightings: newSightings()}
			_, refusal, err := OrderSleep(st, dep, order, nil)
			if err != nil || refusal == nil || refusal.Code != messages.ErrorSleepWakeInFlight || sleepIntentOf(t, st, "residue-1") != 0 {
				t.Fatalf("first sighting: refusal %+v err %v intent %d, want SLEEP_WAKE_IN_FLIGHT and no sleep", refusal, err, sleepIntentOf(t, st, "residue-1"))
			}
			if got := wakesNotLanded(t, st, dep); len(got) != 0 {
				t.Fatalf("WAKE_NOT_LANDED %v on the first sighting", got)
			}
			order.Sightings = seenWakingFor("residue-1", WakeLandingLimit+time.Minute)
			ordered, refusal, err := OrderSleep(st, dep, order, nil)
			if err != nil || refusal != nil || ordered.Level != proto.SleepLevelL2 || sleepIntentOf(t, st, "residue-1") != proto.SleepLevelL2 {
				t.Fatalf("seen past the limit: %+v refusal %+v err %v", ordered, refusal, err)
			}
			if got := wakesNotLanded(t, st, dep); len(got) != 1 {
				t.Fatalf("WAKE_NOT_LANDED = %v, want one", got)
			}
		})
	}
	st, _, dep := residueFixture(t, 40<<30, "bfloat16")
	stillWaking(t, st, dep, "residue-1", time.Minute)
	if _, _, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true}, nil); !errors.Is(err, errNoWakeSightings) {
		t.Fatalf("without sightings: err %v, want errNoWakeSightings", err)
	}
}

func anyStrings(v any) []string {
	raw, _ := v.([]any)
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		str, _ := s.(string)
		out = append(out, str)
	}
	return out
}

// A sleep of several instances is a batch of them: one still waking is held
// back with its own code and params, and the others sleep. A
// deployment-wide order then names them, so the deployment as a whole is
// not under it. A Whole order (a yield, a replica's members) sleeps all it
// names or none.
func TestOrderSleepHoldsBackOnlyTheInstancesStillWaking(t *testing.T) {
	st, node, dep := residueFixture(t, 40<<30, "bfloat16")
	if _, err := st.CreateInstance(&store.Instance{UUID: "residue-2", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning, GPUIndexes: "[0]", NNodes: 1, DesiredStateJSON: sleepSpec("residue-2", 0)}); err != nil {
		t.Fatal(err)
	}
	stillWaking(t, st, dep, "residue-1", time.Minute)

	seen := newSightings()
	whole := SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Instances: []string{"residue-1", "residue-2"}, Whole: true, Sightings: seen}
	if _, refusal, err := OrderSleep(st, dep, whole, nil); err != nil || refusal == nil || refusal.Code != messages.ErrorSleepWakeInFlight {
		t.Fatalf("a whole order: refusal %+v err %v, want SLEEP_WAKE_IN_FLIGHT", refusal, err)
	}
	if sleepIntentOf(t, st, "residue-2") != 0 {
		t.Fatal("a refused whole order put residue-2 to sleep")
	}

	ordered, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true, Sightings: seen}, nil)
	if err != nil || refusal != nil {
		t.Fatalf("refusal %+v err %v", refusal, err)
	}
	if ordered.Level != proto.SleepLevelL2 || !slices.Equal(ordered.Instances, []string{"residue-2"}) || len(ordered.HeldBack) != 1 {
		t.Fatalf("ordered %+v, want residue-2 asleep and residue-1 held back", ordered)
	}
	h := ordered.HeldBack[0]
	if h.Instance != "residue-1" || h.Refusal.Code != messages.ErrorSleepWakeInFlight || !slices.Equal(h.Refusal.Params["instances"].([]string), []string{"residue-1"}) ||
		h.Refusal.Params["limit_sec"] != int(WakeLandingLimit/time.Second) {
		t.Fatalf("held back %+v", h)
	}
	if sleepIntentOf(t, st, "residue-1") != 0 || sleepIntentOf(t, st, "residue-2") != proto.SleepLevelL2 {
		t.Fatalf("intents residue-1 %d residue-2 %d", sleepIntentOf(t, st, "residue-1"), sleepIntentOf(t, st, "residue-2"))
	}
	two, err := st.InstanceByUUID("residue-2")
	if err != nil || !two.SleepHeld {
		t.Fatalf("residue-2 held err %v, want the operator's hold", err)
	}
	fresh, err := st.GetDeployment(dep.ID)
	if err != nil || fresh.DesiredSleep != 0 {
		t.Fatalf("deployment sleep %+v err %v, want the deployment as a whole not under the order", fresh, err)
	}
	if got := wakesNotLanded(t, st, dep); len(got) != 0 {
		t.Fatalf("WAKE_NOT_LANDED %v for a wake within the limit", got)
	}
}
