package planning

import (
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/sleep"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// Every caller's level - an operator's 1 or 2, the automation's auto (0), a
// holder's policy preference - reads as one of the three preferences.
func TestSleepPreferenceReadsEveryLevelVocabulary(t *testing.T) {
	for level, want := range map[int]string{
		proto.SleepLevelL1: yieldpolicy.LevelL1,
		proto.SleepLevelL2: yieldpolicy.LevelL2,
		0:                  yieldpolicy.LevelAuto,
		7:                  yieldpolicy.LevelAuto,
	} {
		if got := SleepPreference(level); got != want {
			t.Fatalf("SleepPreference(%d) = %q, want %q", level, got, want)
		}
	}
}

// The resolution matrix: auto falls back to L2 where the host cannot hold the
// weights, an explicit L1 is refused there, L2 is never refused, and a host
// whose memory is unknown refuses nothing.
func TestResolveSleepLevelMatrix(t *testing.T) {
	st, _, dep := residueFixture(t, 40<<30, "bfloat16")
	insts, err := st.InstancesForDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	roomy := func(string) (int64, int64, bool) { return 100 << 30, 256 << 30, true }
	tight := func(string) (int64, int64, bool) { return 40 << 30, 64 << 30, true }
	unknown := func(string) (int64, int64, bool) { return 0, 0, false }
	for _, tc := range []struct {
		name    string
		pref    string
		host    HostMemory
		want    int
		refused bool
	}{
		{"auto, host holds the weights", yieldpolicy.LevelAuto, roomy, proto.SleepLevelL1, false},
		{"auto, host cannot", yieldpolicy.LevelAuto, tight, proto.SleepLevelL2, false},
		{"auto, host unknown", yieldpolicy.LevelAuto, unknown, proto.SleepLevelL1, false},
		{"auto, no host reader", yieldpolicy.LevelAuto, nil, proto.SleepLevelL1, false},
		{"l1, host holds the weights", yieldpolicy.LevelL1, roomy, proto.SleepLevelL1, false},
		{"l1, host cannot", yieldpolicy.LevelL1, tight, 0, true},
		{"l1, host unknown", yieldpolicy.LevelL1, unknown, proto.SleepLevelL1, false},
		{"l2, host holds the weights", yieldpolicy.LevelL2, roomy, proto.SleepLevelL2, false},
		{"l2, host cannot", yieldpolicy.LevelL2, tight, proto.SleepLevelL2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			level, refusal := ResolveSleepLevel(st, dep, insts, tc.pref, tc.host)
			if level != tc.want || (refusal != nil) != tc.refused {
				t.Fatalf("level %d refusal %+v, want level %d refused %v", level, refusal, tc.want, tc.refused)
			}
			if refusal != nil && refusal.Code != sleep.CodeHostMemoryInsufficient {
				t.Fatalf("refusal code %q", refusal.Code)
			}
		})
	}
}

// OrderSleep writes the order at the resolved level, held or not, on the
// whole deployment or the named instances; a refusal writes nothing.
func TestOrderSleepWritesTheResolvedLevelOrNothing(t *testing.T) {
	tight := func(string) (int64, int64, bool) { return 40 << 30, 64 << 30, true }
	intent := func(t *testing.T, st *store.Store) (int, bool) {
		t.Helper()
		in, err := st.InstanceByUUID("residue-1")
		if err != nil {
			t.Fatal(err)
		}
		return InstanceSleepIntent(in), in.SleepHeld
	}

	t.Run("an explicit L1 the host cannot hold is refused and writes nothing", func(t *testing.T) {
		st, _, dep := residueFixture(t, 40<<30, "bfloat16")
		level, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL1, Mode: proto.SleepModeWait, Held: true}, tight)
		if err != nil || refusal == nil || refusal.Code != sleep.CodeHostMemoryInsufficient || level != 0 {
			t.Fatalf("level %d refusal %+v err %v", level, refusal, err)
		}
		if got, _ := intent(t, st); got != 0 {
			t.Fatalf("a refused order wrote intent %d", got)
		}
		var product *messages.ProductError
		if !errors.As(refusal.Err(), &product) || product.Code() != sleep.CodeHostMemoryInsufficient {
			t.Fatalf("refusal as an error = %v", refusal.Err())
		}
	})

	t.Run("auto falls back to L2 for the whole deployment, held", func(t *testing.T) {
		st, _, dep := residueFixture(t, 40<<30, "bfloat16")
		level, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelAuto, Mode: proto.SleepModeWait, Held: true}, tight)
		if err != nil || refusal != nil || level != proto.SleepLevelL2 {
			t.Fatalf("level %d refusal %+v err %v", level, refusal, err)
		}
		if got, held := intent(t, st); got != proto.SleepLevelL2 || !held {
			t.Fatalf("intent %d held %v, want L2 held", got, held)
		}
	})

	t.Run("a yield names its instances and is not held", func(t *testing.T) {
		st, _, dep := residueFixture(t, 40<<30, "bfloat16")
		level, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelAuto, Mode: proto.SleepModeAbort, Instances: []string{"residue-1"}}, nil)
		if err != nil || refusal != nil || level != proto.SleepLevelL1 {
			t.Fatalf("level %d refusal %+v err %v", level, refusal, err)
		}
		if got, held := intent(t, st); got != proto.SleepLevelL1 || held {
			t.Fatalf("intent %d held %v, want L1 not held", got, held)
		}
	})

	t.Run("an instance no longer the deployment's is the store's not found", func(t *testing.T) {
		st, _, dep := residueFixture(t, 40<<30, "bfloat16")
		_, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Instances: []string{"gone"}}, nil)
		if refusal != nil || !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("refusal %+v err %v, want store.ErrNotFound", refusal, err)
		}
	})

	t.Run("a deployment that cannot sleep is refused at any level", func(t *testing.T) {
		st, _, dep := residueFixture(t, 40<<30, "bfloat16")
		dep.Sleepable = false
		for _, pref := range yieldpolicy.SleepLevels {
			_, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: pref, Mode: proto.SleepModeWait}, nil)
			if err != nil || refusal == nil || refusal.Code != sleep.CodeNotEnabled {
				t.Fatalf("%s: refusal %+v err %v", pref, refusal, err)
			}
		}
		if got, _ := intent(t, st); got != 0 {
			t.Fatalf("a refused order wrote intent %d", got)
		}
	})
}

// No sleep is ordered for an instance whose wake has not landed: the
// engine's report from before the wake would make it read as asleep at
// once (ADR 0059, 2026-12-09 amendment). Every kind of order is refused
// with SLEEP_WAKE_IN_FLIGHT and writes nothing; the refusal says how long
// ago the wake was ordered when the timeline tells, and once the wake
// lands the same order goes through.
func TestOrderSleepRefusesAnInstanceStillWaking(t *testing.T) {
	st, _, dep := residueFixture(t, 40<<30, "bfloat16")
	// Ordered awake (the fixture's intent is 0), still reporting L2.
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "residue-1", State: proto.InstRunning, SleepLevel: 2}); err != nil {
		t.Fatal(err)
	}
	intent := func() int {
		t.Helper()
		in, err := st.InstanceByUUID("residue-1")
		if err != nil {
			t.Fatal(err)
		}
		return InstanceSleepIntent(in)
	}
	orders := map[string]SleepOrder{
		"an operator's held sleep of the deployment": {Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true},
		"an operator's sleep of the replica":         {Pref: yieldpolicy.LevelL1, Mode: proto.SleepModeWait, Held: true, Instances: []string{"residue-1"}},
		"a yield naming the instance":                {Pref: yieldpolicy.LevelAuto, Mode: proto.SleepModeAbort, Instances: []string{"residue-1"}},
		"an idle sleep of the sleepers":              {Pref: yieldpolicy.LevelAuto, Mode: proto.SleepModeWait},
	}
	for name, order := range orders {
		level, refusal, err := OrderSleep(st, dep, order, nil)
		if err != nil || refusal == nil || refusal.Code != messages.ErrorSleepWakeInFlight || level != 0 {
			t.Fatalf("%s: level %d refusal %+v err %v", name, level, refusal, err)
		}
		if got, ok := refusal.Params["instances"].([]string); !ok || len(got) != 1 || got[0] != "residue-1" {
			t.Fatalf("%s: instances %#v", name, refusal.Params["instances"])
		}
		if _, ok := refusal.Params["waited_sec"]; ok {
			t.Fatalf("%s: waited_sec %v with no wake on the timeline", name, refusal.Params["waited_sec"])
		}
		if got := intent(); got != 0 {
			t.Fatalf("%s: a refused order wrote intent %d", name, got)
		}
	}

	ordered := time.Now().UTC().Add(-90 * time.Second)
	if err := st.DB().Create(&store.InstanceEvent{DeploymentID: dep.ID, Kind: store.EventKindLifecycle, Code: store.EventWakeOrdered, Data: `{"instances":["residue-1"]}`, CreatedAt: ordered}).Error; err != nil {
		t.Fatal(err)
	}
	_, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true}, nil)
	if err != nil || refusal == nil {
		t.Fatalf("refusal %+v err %v", refusal, err)
	}
	if waited, ok := refusal.Params["waited_sec"].(int); !ok || waited < 90 || waited > 120 {
		t.Fatalf("waited_sec %#v, want the 90 s since the wake was ordered", refusal.Params["waited_sec"])
	}
	var product *messages.ProductError
	if !errors.As(refusal.Err(), &product) || product.Code() != messages.ErrorSleepWakeInFlight {
		t.Fatalf("refusal as an error = %v", refusal.Err())
	}

	// The wake lands: the same order goes through.
	if err := st.UpdateInstanceStatus(proto.InstanceStatus{UUID: "residue-1", State: proto.InstRunning, SleepLevel: 0}); err != nil {
		t.Fatal(err)
	}
	level, refusal, err := OrderSleep(st, dep, SleepOrder{Pref: yieldpolicy.LevelL2, Mode: proto.SleepModeWait, Held: true}, nil)
	if err != nil || refusal != nil || level != proto.SleepLevelL2 || intent() != proto.SleepLevelL2 {
		t.Fatalf("after the wake landed: level %d refusal %+v err %v intent %d", level, refusal, err, intent())
	}
}
