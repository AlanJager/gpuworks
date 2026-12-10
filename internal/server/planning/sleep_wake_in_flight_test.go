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

// newSightings is a server's memory of the wakes it saw in flight, the one
// lifecycle.Orders keeps.
func newSightings() WakeSightings { return new(lifecycle.Orders).Sightings() }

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

// A wake not landed within WakeLandingLimit of its order (of the server's
// first sighting of it in flight, when the timeline does not place the
// order) has failed: it holds nothing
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

// Missing evidence is never read as the limit having passed: a wake whose
// order the timeline does not name (the entry was lost: a term ended, or a
// write failed, between the order and its entry, before the two were written
// together) is held back for the limit from the server's first sighting of
// it in flight. Once it has been seen in flight for the limit, the sleep
// goes ahead with one WAKE_NOT_LANDED. Asked without the server's sightings,
// the guard fails rather than guess.
func TestOrderSleepCountsAWakeWithNoOrderOnTheTimelineFromItsFirstSighting(t *testing.T) {
	st, _, dep := residueFixture(t, 40<<30, "bfloat16")
	stillWaking(t, st, dep, "residue-1", 0)
	order := SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true, Sightings: newSightings()}
	_, refusal, err := OrderSleep(st, dep, order, nil)
	if err != nil || refusal == nil || refusal.Code != messages.ErrorSleepWakeInFlight || sleepIntentOf(t, st, "residue-1") != 0 {
		t.Fatalf("first sighting: refusal %+v err %v intent %d, want SLEEP_WAKE_IN_FLIGHT and no sleep", refusal, err, sleepIntentOf(t, st, "residue-1"))
	}
	if _, ok := refusal.Params["waited_sec"]; ok {
		t.Fatalf("waited_sec %v with no wake order on the timeline", refusal.Params["waited_sec"])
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

	t.Run("without the server's sightings", func(t *testing.T) {
		st, _, dep := residueFixture(t, 40<<30, "bfloat16")
		stillWaking(t, st, dep, "residue-1", time.Minute)
		if _, _, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true}, nil); !errors.Is(err, errNoWakeSightings) {
			t.Fatalf("without sightings: err %v, want errNoWakeSightings", err)
		}
	})
}

// A wake the timeline places is counted from its order, however late this
// server first saw it in flight: a server that took over, or one asked for
// the first time, does not give a wake ordered past the limit another limit
// to land. The sleep goes ahead at once with one WAKE_NOT_LANDED and the
// order's waited_sec.
func TestOrderSleepCountsAWakeOnTheTimelineFromItsOrder(t *testing.T) {
	st, _, dep := residueFixture(t, 40<<30, "bfloat16")
	stillWaking(t, st, dep, "residue-1", WakeLandingLimit+time.Minute)
	ordered, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true, Sightings: newSightings()}, nil)
	if err != nil || refusal != nil || ordered.Level != proto.SleepLevelL2 || sleepIntentOf(t, st, "residue-1") != proto.SleepLevelL2 {
		t.Fatalf("first sighting of a wake ordered past the limit: %+v refusal %+v err %v", ordered, refusal, err)
	}
	got := wakesNotLanded(t, st, dep)
	if len(got) != 1 {
		t.Fatalf("WAKE_NOT_LANDED = %v, want one", got)
	}
	if waited, ok := got[0]["waited_sec"].(float64); !ok || waited < float64((WakeLandingLimit+time.Minute)/time.Second) {
		t.Fatalf("waited_sec %v, want the time since the order", got[0]["waited_sec"])
	}
}

// wakeOrderAt is a timeline that places one wake order, or none.
type wakeOrderAt struct {
	at time.Time
	ok bool
}

func (w wakeOrderAt) LatestWakeOrderAt(uint, []string, time.Time) (time.Time, bool, error) {
	return w.at, w.ok, nil
}

// A sleep may ask about a waking replica seldom - an operator now and again,
// nothing else looking - with gaps longer than the limit. That neither
// restarts the count of a wake the timeline places (counted from its order)
// nor that of one it does not (counted from the first sighting, which a gap
// shorter than the lookback does not reset): a wake that never lands is held
// back for the limit, not for good (rev-g5 B1).
func TestAWakePastTheLimitHoldsNothingBackHoweverSeldomASleepAsks(t *testing.T) {
	in := store.Instance{UUID: "w-1", DeploymentID: 1, State: proto.InstRunning, SleepLevel: 2, DesiredStateJSON: `{"uuid":"w-1","desired_sleep":0}`}
	insts := []store.Instance{in}
	if !WakeInFlight(insts, &insts[0]) {
		t.Fatal("fixture: wake not in flight")
	}
	t0 := time.Now()
	asks := []time.Time{t0, t0.Add(11 * time.Minute), t0.Add(22 * time.Minute), t0.Add(33 * time.Minute)}

	t.Run("an order on the timeline", func(t *testing.T) {
		seen, order := newSightings(), wakeOrderAt{at: t0.Add(-15 * time.Minute), ok: true}
		for _, now := range asks {
			held, failed, err := WakesHeldBack(order, seen, 1, insts, insts, now)
			if err != nil {
				t.Fatal(err)
			}
			if len(held) != 0 || len(failed) != 1 || failed[0].Waited != now.Sub(order.at) {
				t.Fatalf("ask at order+%v: held %+v failed %+v, want the wake failed", now.Sub(order.at), held, failed)
			}
		}
	})
	t.Run("no order on the timeline", func(t *testing.T) {
		seen := newSightings()
		for i, now := range asks {
			held, failed, err := WakesHeldBack(wakeOrderAt{}, seen, 1, insts, insts, now)
			if err != nil {
				t.Fatal(err)
			}
			if wantHeld := i == 0; (len(held) == 1) != wantHeld || (len(failed) == 1) == wantHeld {
				t.Fatalf("ask at first sighting+%v: held %+v failed %+v, want held only on the first ask", now.Sub(t0), held, failed)
			}
		}
	})
}

// A sighting is kept for as long as the guard looks back for an order, so a
// wake whose order has dropped out of that reach still has a first sighting
// to count from.
func TestSightingsAreKeptForAsLongAsTheGuardLooksBackForAnOrder(t *testing.T) {
	if wakeOrderLookback != lifecycle.WakeSightingsKeep {
		t.Fatalf("wake order lookback %v, sightings kept %v", wakeOrderLookback, lifecycle.WakeSightingsKeep)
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

// A sleep of several instances holds back the ones still waking: each is held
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
