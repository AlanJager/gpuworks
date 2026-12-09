package planning

import (
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A sleep ordered while the instance's wake has not landed would read as
// landed at once: the engine still reports the level it is waking from, and
// the ledger charges a sleeper whose report says it sleeps only its residue
// (chargesResidue). The cards it is taking back would read as free, and
// another deployment would be woken onto them (GWKS-979). So no sleep is
// ordered for an instance whose wake is in flight (WakeInFlight): the order
// is refused with SLEEP_WAKE_IN_FLIGHT, and its sender tries again once the
// wake lands - the residency arbiter on its next look, a schedule on its
// next tick, an operator when the console says so (ADR 0059, 2026-12-09
// amendment).
//
// The guard stands in for what the agent's report does not say: which order
// it answers. Once a report carries the generation of the order it answers
// (GWKS-999), a report from before the wake no longer reads as landed and
// this guard can narrow to what that leaves.

// WakesInFlight are the instances of named whose wake is in flight
// (WakeInFlight), read against all the deployment's instances insts (a
// multi-node replica's followers report with their leader).
func WakesInFlight(insts, named []store.Instance) []store.Instance {
	var out []store.Instance
	for i := range named {
		if WakeInFlight(insts, &named[i]) {
			out = append(out, named[i])
		}
	}
	return out
}

// wakeOrderReads is what WakeInFlightRefusal reads: when the wake was
// ordered (store.Store.LatestWakeOrderAt).
type wakeOrderReads interface {
	LatestWakeOrderAt(depID uint, uuids []string, since time.Time) (time.Time, bool, error)
}

// wakeOrderLookback is how far back WakeInFlightRefusal looks for the wake
// order; a wake older than that is reported without how long it waited.
const wakeOrderLookback = time.Hour

// WakeInFlightRefusal is the refusal of a sleep that names the instances
// waking: SLEEP_WAKE_IN_FLIGHT with their uuids and, when the timeline says
// when their wake was ordered, waited_sec - how long it has been in flight
// at now.
func WakeInFlightRefusal(st wakeOrderReads, dep *store.Deployment, waking []store.Instance, now time.Time) (*SleepRefusal, error) {
	uuids := instanceUUIDs(waking)
	params := map[string]any{"instances": uuids}
	at, ok, err := st.LatestWakeOrderAt(dep.ID, uuids, now.Add(-wakeOrderLookback))
	if err != nil {
		return nil, err
	}
	if ok {
		params["waited_sec"] = max(int(now.Sub(at).Seconds()), 0)
	}
	return &SleepRefusal{Code: messages.ErrorSleepWakeInFlight, Params: params}, nil
}
