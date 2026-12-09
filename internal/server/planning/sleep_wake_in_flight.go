package planning

import (
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A sleep ordered while the instance's wake has not landed would read as
// landed at once: the engine still reports the level it is waking from, and
// the ledger charges a sleeper whose report says it sleeps only its residue
// (chargesResidue). The cards it is taking back would read as free, and
// another deployment would be woken onto them (GWKS-979). So no sleep is
// ordered for an instance whose wake is in flight (WakeInFlight): that
// instance is held back with SLEEP_WAKE_IN_FLIGHT and the order goes on for
// the others; its sender tries again once the wake lands - the residency
// arbiter on its next look, a schedule on its next tick, an operator when
// the console says so (ADR 0059, 2026-12-09 amendment).
//
// A wake that has not landed within WakeLandingLimit has failed: the agent
// gave the order up, or never got it. It holds nothing back from then on, and
// the first sleep that goes ahead over it records WAKE_NOT_LANDED; should the
// wake land after all, the arbiter's look at cards charged more than they
// hold corrects what that leaves.
//
// The guard stands in for what the agent's report does not say: which order
// it answers. Once a report carries the generation of the order it answers
// (GWKS-999), a report from before the wake no longer reads as landed and
// this guard can narrow to what that leaves.

// WakeLandingLimit is how long a wake has to land: as long as the agent
// gives one wake order (proto.SleepOrderTimeout).
const WakeLandingLimit = proto.SleepOrderTimeout

// EventWakeNotLanded is the timeline code of a wake that did not land within
// WakeLandingLimit, recorded on the deployment when a sleep goes ahead over
// it. Params: instances, waited_sec (absent when the timeline does not say
// when the wake was ordered), limit_sec.
const EventWakeNotLanded = "WAKE_NOT_LANDED"

// WakingInstance is an instance whose wake is in flight, and how long ago the
// wake was ordered when the timeline says (Known).
type WakingInstance struct {
	Instance store.Instance
	Waited   time.Duration
	Known    bool
}

// wakeOrderReads is what the guard reads: when a wake was ordered
// (store.Store.LatestWakeOrderAt).
type wakeOrderReads interface {
	LatestWakeOrderAt(depID uint, uuids []string, since time.Time) (time.Time, bool, error)
}

// wakeOrderLookback is how far back the guard looks for a wake order. It is
// longer than WakeLandingLimit, so a wake no order names in it is past the
// limit: every path that wakes an instance records the order.
const wakeOrderLookback = time.Hour

// WakesHeldBack splits the instances of named whose wake is in flight
// (WakeInFlight, read against all the deployment's instances insts) into
// those the guard holds back, ordered within WakeLandingLimit, and those
// whose wake has failed: ordered longer ago, or not within the lookback. It
// reads the timeline only for an instance whose wake is in flight.
func WakesHeldBack(st wakeOrderReads, depID uint, insts, named []store.Instance, now time.Time) (held, failed []WakingInstance, err error) {
	for i := range named {
		if !WakeInFlight(insts, &named[i]) {
			continue
		}
		at, ok, err := st.LatestWakeOrderAt(depID, []string{named[i].UUID}, now.Add(-wakeOrderLookback))
		if err != nil {
			return nil, nil, err
		}
		w := WakingInstance{Instance: named[i], Known: ok}
		if ok {
			w.Waited = max(now.Sub(at), 0)
		}
		if ok && w.Waited <= WakeLandingLimit {
			held = append(held, w)
		} else {
			failed = append(failed, w)
		}
	}
	return held, failed, nil
}

// WakeHeldBack says the instance's wake is in flight and within
// WakeLandingLimit (WakesHeldBack): a sleep ordered now would hold it back.
func WakeHeldBack(st wakeOrderReads, depID uint, insts []store.Instance, in *store.Instance, now time.Time) (bool, error) {
	if !WakeInFlight(insts, in) {
		return false, nil
	}
	held, _, err := WakesHeldBack(st, depID, insts, []store.Instance{*in}, now)
	return len(held) > 0, err
}

// WakeInFlightRefusal is the refusal of a sleep of the waking instances held
// back: SLEEP_WAKE_IN_FLIGHT with their uuids, limit_sec (WakeLandingLimit)
// and, when the timeline says when their wake was ordered, waited_sec - the
// longest among them.
func WakeInFlightRefusal(waking []WakingInstance) *SleepRefusal {
	uuids := make([]string, 0, len(waking))
	params := map[string]any{"limit_sec": int(WakeLandingLimit / time.Second)}
	for _, w := range waking {
		uuids = append(uuids, w.Instance.UUID)
		if !w.Known {
			continue
		}
		if have, seen := params["waited_sec"].(int); !seen || int(w.Waited/time.Second) > have {
			params["waited_sec"] = int(w.Waited / time.Second)
		}
	}
	params["instances"] = uuids
	return &SleepRefusal{Code: messages.ErrorSleepWakeInFlight, Params: params}
}

// HeldBackInstance is one instance a sleep order held back, and why: the
// refusal a sleep of it alone would get.
type HeldBackInstance struct {
	Instance string
	Refusal  *SleepRefusal
}

// heldBackOf is each held instance with its own refusal.
func heldBackOf(held []WakingInstance) []HeldBackInstance {
	out := make([]HeldBackInstance, 0, len(held))
	for _, w := range held {
		out = append(out, HeldBackInstance{Instance: w.Instance.UUID, Refusal: WakeInFlightRefusal([]WakingInstance{w})})
	}
	return out
}

// eventWrites is what recordWakesNotLanded writes: a deployment's timeline
// entry (store.Store.AddDeploymentEventCode).
type eventWrites interface {
	AddDeploymentEventCode(tenant store.TenantID, deploymentID uint, kind, code string, params map[string]any)
}

// recordWakesNotLanded records the failed wakes a sleep went ahead over.
func recordWakesNotLanded(st eventWrites, dep *store.Deployment, failed []WakingInstance) {
	if len(failed) == 0 {
		return
	}
	uuids := make([]string, 0, len(failed))
	params := map[string]any{"limit_sec": int(WakeLandingLimit / time.Second)}
	for _, w := range failed {
		uuids = append(uuids, w.Instance.UUID)
		if w.Known {
			if have, seen := params["waited_sec"].(int); !seen || int(w.Waited/time.Second) > have {
				params["waited_sec"] = int(w.Waited / time.Second)
			}
		}
	}
	params["instances"] = uuids
	st.AddDeploymentEventCode(dep.TenantID, dep.ID, store.EventKindAutomation, EventWakeNotLanded, params)
}
