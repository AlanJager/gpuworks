//go:build linux && dqlite

package app

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// inferenceRoleObservation is the last leadership edge the controller saw.
// The proxy reads it when a new inference request starts.
type inferenceRoleObservation struct {
	mu      sync.Mutex
	seen    bool
	leader  bool
	changed bool
}

// Role observation controls lifetime only. Store scheduling transactions still
// constrain commits; observing a leader is neither a quorum grant nor an RPC fence.
//
// The supervisor is the one owner of whether the controller runs: while this
// member leads and grace holds no proof-expiry window
// (closed_business_grace.go); nil grace has none.
func (a *App) runLeaderController(ctx context.Context, grace *proofGrace, run func(context.Context)) {
	superviseControllerFrom(ctx, a.inferenceRoleHeld(), grace.leadsUnlessHeld(a.store.LocalSchedulingLeader), run, a.log, time.Second, 2*time.Second, func(leader bool) error {
		if leader {
			if err := a.store.BeginSchedulingLeadership(ctx); err != nil {
				return err
			}
			a.noteInferenceRole(true)
			return nil
		}
		a.noteInferenceRole(false)
		return a.store.NoteSchedulingLeadership(ctx, false)
	}, a.restoredSchedulingOpen, grace.Wake())
}

func (a *App) noteInferenceRole(leader bool) {
	a.inferenceRole.mu.Lock()
	defer a.inferenceRole.mu.Unlock()
	if a.inferenceRole.seen && a.inferenceRole.leader != leader {
		a.inferenceRole.changed = true
	}
	a.inferenceRole.seen = true
	a.inferenceRole.leader = leader
}

// inferenceRoleHeld reports that this process last recorded itself as the
// database leader: an earlier controller ended without losing the role.
func (a *App) inferenceRoleHeld() bool {
	a.inferenceRole.mu.Lock()
	defer a.inferenceRole.mu.Unlock()
	return a.inferenceRole.seen && a.inferenceRole.leader
}

func (a *App) inferenceDatabaseRoleChanged(context.Context) bool {
	a.inferenceRole.mu.Lock()
	defer a.inferenceRole.mu.Unlock()
	changed := a.inferenceRole.changed
	a.inferenceRole.changed = false
	return changed
}

func superviseController(ctx context.Context, observe func(context.Context) (bool, error), run func(context.Context), log *slog.Logger, interval, observationTimeout time.Duration, onRole func(bool) error, schedulingOpen func() bool) {
	superviseControllerFrom(ctx, false, observe, run, log, interval, observationTimeout, onRole, schedulingOpen, nil)
}

// superviseControllerFrom is superviseController for a supervisor that
// replaces an earlier one in the same process. held says the earlier one
// ended while this member still had the role, so no loss was journaled; the
// first start is then journaled as a restart. The restart line contains the
// start line, so a reader that looks for the start line still sees the role.
//
// wake, when it fires, makes the supervisor observe again before the interval
// ends; nil waits out the interval.
func superviseControllerFrom(ctx context.Context, held bool, observe func(context.Context) (bool, error), run func(context.Context), log *slog.Logger, interval, observationTimeout time.Duration, onRole func(bool) error, schedulingOpen func() bool, wake <-chan struct{}) {
	var cancel context.CancelFunc
	var done <-chan struct{}
	drain := func() {
		if cancel != nil {
			cancel()
			<-done
			cancel, done = nil, nil
		}
	}
	defer drain()
	for ctx.Err() == nil {
		observation, finish := context.WithTimeout(ctx, observationTimeout)
		local, err := observe(observation)
		if err == nil {
			err = observation.Err()
		}
		finish()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Debug("observe local scheduling role", "err", err)
		}
		if !local || err != nil {
			// A role the earlier supervisor still held is lost here too, and
			// is journaled and recorded the same way although no controller
			// of this supervisor is running.
			if cancel != nil || held {
				held = false
				log.Info("stopping controller after local scheduling role lost")
				drain()
				if onRole != nil {
					if err := onRole(false); err != nil {
						// Bounded: the role could not be observed and the
						// advance did not reach the database in time. This
						// member stays fenced; the next leader advances.
						log.Info("record scheduling leadership loss", "err", err)
					}
				}
				// Do not reuse a role observed before the old work finished draining.
				continue
			}
		} else if cancel == nil && openScheduling(schedulingOpen) {
			ready := true
			if onRole != nil {
				if err := onRole(true); err != nil {
					log.Debug("commit scheduling leadership", "err", err)
					ready = false
				}
			}
			if ready {
				child, stop := context.WithCancel(ctx)
				completed := make(chan struct{})
				cancel, done = stop, completed
				go func() { defer close(completed); run(child) }()
				if held {
					held = false
					log.Info("restarting controller on local database leader")
				} else {
					log.Info("starting controller on local database leader")
				}
			}
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-done:
			// Unexpected controller exit is retried only after a fresh observation.
			cancel()
			cancel, done = nil, nil
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			case <-wake:
			}
		case <-timer.C:
		case <-wake:
		}
		timer.Stop()
	}
}

// openScheduling treats a missing gate as ordinary leadership.
func openScheduling(schedulingOpen func() bool) bool {
	if schedulingOpen == nil {
		return true
	}
	return schedulingOpen()
}

// schedulingAllowed keeps scheduling closed during disaster recovery until the
// old member is isolated. A cluster id change is not isolation. A nil recovery
// is ordinary leadership and is not a restore.
func schedulingAllowed(recovery func() *DisasterRecovery) bool {
	if recovery == nil {
		return true
	}
	state := recovery()
	if state == nil {
		return true
	}
	if !state.Isolated {
		return false
	}
	resumed, err := ResumeRecoveryScheduling(*state)
	if err != nil || !resumed.Scheduling {
		return false
	}
	*state = resumed
	return true
}
