package automation

import (
	"time"
)

// A schedule's sleep is not ordered while a wake of the deployment is in
// flight: the order would be refused (ErrWakeLanding, SLEEP_WAKE_IN_FLIGHT),
// since a sleep sent then reads as landed on the engine's report from before
// the wake (ADR 0059, 2026-12-09 amendment). It is no failure: the
// occurrence waits for the wake to land and is then carried out. Before it
// is claimed the occurrence simply stays due (schedules), which a new
// leadership term sees as well; one claimed and then refused - a wake
// ordered between the look and the claim - waits in sleepsAwaiting, this term's
// memory. Either way, an occurrence the wake outlasts past the catch-up
// window is given up with a coded SCHEDULE_ACTION_SKIPPED.

// ReasonWakeLanding is the reason_code of a scheduled sleep given up because
// a wake outlasted its window: the code of the refusal it kept meeting
// (messages.ErrorSleepWakeInFlight, pinned by a test in the app package).
const ReasonWakeLanding = "SLEEP_WAKE_IN_FLIGHT"

// awaitLanding keeps a claimed sleep occurrence until the wake lands.
func (e *Evaluator) awaitLanding(s Schedule, at time.Time) {
	if e.sleepsAwaiting == nil {
		e.sleepsAwaiting = map[uint]time.Time{}
	}
	e.sleepsAwaiting[s.ID] = at
	e.log.Info("automation: scheduled sleep waits for a wake to land", "schedule", s.ID, "deployment", s.DeploymentID)
}

// sleepsLanding carries out the claimed sleep occurrences that waited for a
// wake, once it has landed; one the wake outlasts past the catch-up window
// is given up. A schedule deleted or changed to another action since is
// dropped.
func (e *Evaluator) sleepsLanding(now time.Time, schedules []Schedule) {
	if len(e.sleepsAwaiting) == 0 {
		return
	}
	byID := make(map[uint]Schedule, len(schedules))
	for _, s := range schedules {
		byID[s.ID] = s
	}
	for id, at := range e.sleepsAwaiting {
		s, ok := byID[id]
		if !ok || s.Action != "sleep" {
			delete(e.sleepsAwaiting, id)
			continue
		}
		if now.Sub(at) > e.catchUp {
			delete(e.sleepsAwaiting, id)
			e.wakeOutlasted(s, at)
			continue
		}
		if e.actions.WakeLanding(s.DeploymentID) {
			continue
		}
		delete(e.sleepsAwaiting, id)
		e.carry(s, at)
	}
}

// wakeOutlasted records a scheduled sleep given up because a wake in flight
// outlasted its window.
func (e *Evaluator) wakeOutlasted(s Schedule, at time.Time) {
	e.actions.Record(s.DeploymentID, EventScheduleActionSkipped, map[string]any{
		"trigger": TriggerSchedule, "schedule_id": s.ID, "scheduled_at": at.UTC().Format(time.RFC3339),
		"action": s.Action, "level": s.SleepLevel, "reason_code": ReasonWakeLanding,
	})
}
