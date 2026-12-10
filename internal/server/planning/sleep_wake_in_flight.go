package planning

import (
	"errors"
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
// A wake has WakeLandingLimit to land, from its order. Past that it has
// failed: the agent gave the order up, or never got it. It holds nothing
// back from then on, and the first sleep that goes ahead over it records
// WAKE_NOT_LANDED; should the wake land after all, the arbiter's look at
// cards charged more than they hold corrects what that leaves. A wake whose
// order the timeline does not show is not taken as past the limit: it is
// counted from the first time this server saw it in flight (WakeSightings),
// a sighting kept until the wake is seen landed or for as long as the guard
// looks back for an order, however seldom a sleep asks.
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

// WakeSightings is when this server first saw each instance's wake in
// flight (lifecycle.WakeSightings): Sighted notes it seen so at now and
// returns the first time; Landed forgets an instance seen with no wake in
// flight.
type WakeSightings interface {
	Sighted(uuid string, now time.Time) time.Time
	Landed(uuid string)
}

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

// errNoWakeSightings is the guard asked without the server's sightings: it
// could neither hold an instance back for long enough nor let it go.
var errNoWakeSightings = errors.New("planning: a sleep's wake guard needs the server's wake sightings")

// wakeOrderLookback is how far back the guard looks for a wake order.
const wakeOrderLookback = time.Hour

// WakesHeldBack splits the instances of named whose wake is in flight
// (WakeInFlight, read against all the deployment's instances insts) into
// those the guard holds back and those whose wake has failed: not landed
// within WakeLandingLimit of its order when the timeline, looking back
// wakeOrderLookback, says when that was, and of its first sighting in seen
// when it does not. It notes every in-flight instance in seen either way, so
// one whose order drops out of the timeline's reach still has a sighting to
// count from. It reads the timeline only for an instance whose wake is in
// flight, and forgets in seen the named instances it finds with none.
func WakesHeldBack(st wakeOrderReads, seen WakeSightings, depID uint, insts, named []store.Instance, now time.Time) (held, failed []WakingInstance, err error) {
	if seen == nil {
		return nil, nil, errNoWakeSightings
	}
	for i := range named {
		if !WakeInFlight(insts, &named[i]) {
			seen.Landed(named[i].UUID)
			continue
		}
		start := seen.Sighted(named[i].UUID, now)
		at, ok, err := st.LatestWakeOrderAt(depID, []string{named[i].UUID}, now.Add(-wakeOrderLookback))
		if err != nil {
			return nil, nil, err
		}
		w := WakingInstance{Instance: named[i], Known: ok}
		if ok {
			w.Waited = max(now.Sub(at), 0)
			start = at
		}
		if now.Sub(start) <= WakeLandingLimit {
			held = append(held, w)
		} else {
			failed = append(failed, w)
		}
	}
	return held, failed, nil
}

// WakeHeldBack says the instance's wake is in flight and a sleep ordered now
// would hold it back (WakesHeldBack).
func WakeHeldBack(st wakeOrderReads, seen WakeSightings, depID uint, insts []store.Instance, in *store.Instance, now time.Time) (bool, error) {
	held, _, err := WakesHeldBack(st, seen, depID, insts, []store.Instance{*in}, now)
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
