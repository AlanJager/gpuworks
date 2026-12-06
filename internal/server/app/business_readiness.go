//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// serveReadiness answers GET /api/v1/readyz on an installed business
// generation. It answers from the member's current state and never waits:
// not for a renewal in flight, not for a proof, not for anything an entry's
// check timeout would have to cover. A member whose proof has less than its
// tier's readiness margin left is about to stop admitting and says so at
// once, before the business read; one whose proof has expired was already
// refused at the gate's entry.
//
// The business read is bounded by the tier's entry check: a member that can
// reach no leader (cut off from its peers, or in an election longer than the
// check) answers 503 request_deadline inside the check timeout instead of
// letting the check time out. The read leaves with step 5b of ADR 0109.
//
// The rule is the proof's readyAt on the current result, so a member state
// snapshot carrying the proof's validity can answer the same without this
// gate.
func (g *businessHandlerGate) serveReadiness(w http.ResponseWriter, r *http.Request, active *businessHandler, handler http.Handler, started time.Time) {
	eligibility := g.materialEligibility.Load()
	epoch := eligibility.readinessEpoch()
	if g.materialRequired.Load() {
		if ready, reason, remaining := g.readiness(eligibility); !ready {
			g.refuse(w, r, reason)
			g.logReadinessRejection(r, "before_read", reason, started, remaining, eligibility.readinessMargin())
			return
		}
	}
	// The business read can outlast this handler's admission. Buffer only
	// this fixed response; a successful read is published after a final
	// generation and proof check. The read is never repeated, and ordinary
	// in-flight business keeps its existing lifecycle.
	response, missed := g.boundedReadinessRead(r, active, handler, eligibility.readinessReadBound())
	if missed {
		g.refuse(w, r, refusalRequestDeadline)
		g.logReadinessRejection(r, "read_bound", refusalRequestDeadline, started, 0, 0)
		return
	}
	if current, reason := g.readinessCurrent(r, active, eligibility, epoch); !current {
		g.refuse(w, r, reason)
		g.logReadinessRejection(r, "post_sql", reason, started, 0, 0)
		return
	}
	if g.materialRequired.Load() {
		// The read may have crossed the margin: an entry should stop choosing
		// this member before its business closes.
		if ready, reason, remaining := g.readiness(eligibility); !ready {
			g.refuse(w, r, reason)
			g.logReadinessRejection(r, "final_publish", reason, started, remaining, eligibility.readinessMargin())
			return
		}
	}
	// The margin check is the last decision; the generation it stood on must
	// still be the one answering.
	if current, reason := g.readinessCurrent(r, active, eligibility, epoch); !current {
		g.refuse(w, r, reason)
		g.logReadinessRejection(r, "final_publish", reason, started, 0, 0)
		return
	}
	response.replay(w)
}

// boundedReadinessRead runs readyz's business read for at most bound. A read
// that cannot reach a leader may take longer than its context to give up
// (the database client retries its connection), so the answer does not wait
// for it: past the bound the read is cancelled and left to finish on its
// own, still counted against the generation, so a withdrawal drains it. The
// buffered response is then never read again. missed reports a read that did
// not answer within the bound. A read that fails earlier, inside the bound,
// answers as it always did: the API's own 503, without a refusal code.
func (g *businessHandlerGate) boundedReadinessRead(r *http.Request, active *businessHandler, handler http.Handler, bound time.Duration) (*capturingResponse, bool) {
	response := &capturingResponse{}
	read, cancelRead := context.WithTimeout(r.Context(), bound)
	// This request already holds the generation, so it is not drained yet.
	g.mu.Lock()
	active.inFlight++
	g.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer g.leave(active)
		handler.ServeHTTP(response, r.WithContext(read))
	}()
	select {
	case <-done:
		missed := response.status != http.StatusOK && errors.Is(read.Err(), context.DeadlineExceeded) && r.Context().Err() == nil
		cancelRead()
		return response, missed
	case <-read.Done():
		cancelRead()
		return nil, r.Context().Err() == nil
	}
}

// readinessCurrent reports whether the generation and the proof a readiness
// probe started on still stand, and why not.
func (g *businessHandlerGate) readinessCurrent(r *http.Request, active *businessHandler, eligibility *materialEligibility, epoch uint64) (bool, string) {
	g.mu.Lock()
	current := g.active == active && !active.retired
	g.mu.Unlock()
	if !current {
		return false, refusalGenerationChanged
	}
	if r.Context().Err() != nil {
		return false, refusalRequestCanceled
	}
	if !g.materialRequired.Load() {
		return true, ""
	}
	if g.materialEligibility.Load() != eligibility {
		return false, refusalProofOwnerChanged
	}
	if valid, reason := eligibility.readinessEpochMatchesResult(epoch); !valid {
		return false, reason
	}
	valid, reason, _ := g.admission(0)
	return valid, reason
}

// proofReady is the readiness rule on the member's proof as readyz applies
// it before its business read, without the read: the proof is valid with
// at least the readiness margin left, and no grace window holds. A gate that
// requires no proof, and nil, have no rule.
func (g *businessHandlerGate) proofReady() bool {
	if g == nil || !g.materialRequired.Load() {
		return true
	}
	ready, _, _ := g.readiness(g.materialEligibility.Load())
	return ready
}

// readiness is the readiness rule as the gate reads it: the proof's readiness
// on the current result, refused with proof_expired while the closed member's
// proof-expiry grace window holds, as admission is.
func (g *businessHandlerGate) readiness(eligibility *materialEligibility) (bool, string, time.Duration) {
	ready, reason, remaining := eligibility.readiness()
	if g.grace.Active() {
		return false, refusalProofExpired, 0
	}
	return ready, reason, remaining
}

// readiness is the readiness rule on the current result: eligible, and with
// at least the tier's margin of lifetime left. It never waits and never
// starts a proof; ordinary admission is EligibleFor(0).
func (e *materialEligibility) readiness() (bool, string, time.Duration) {
	if e == nil {
		return false, "proof_missing", 0
	}
	return e.eligibleForResult(e.readinessMargin())
}

// readinessMargin is the margin readiness requires; zero without a worker.
func (e *materialEligibility) readinessMargin() time.Duration {
	if e == nil {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.timing.margin()
}

// readinessReadBound is how long readyz may spend on its business read.
func (e *materialEligibility) readinessReadBound() time.Duration {
	if e == nil {
		return materialProofTimingFor(storagetier.Standard).readBound()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.timing.readBound()
}

// proofWindow is the lifetime of one proof at the worker's timing.
func (e *materialEligibility) proofWindow() time.Duration {
	if e == nil {
		return materialProofTimingFor(storagetier.Standard).window()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.timing.window()
}

func (e *materialEligibility) readinessEpoch() uint64 {
	if e == nil {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.epoch
}

func (e *materialEligibility) readinessEpochMatchesResult(epoch uint64) (bool, string) {
	if e == nil {
		return false, "proof_missing"
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// A stopped or cancelled worker says so; both also move the epoch.
	if e.stopped {
		return false, "stopped"
	}
	if e.runCtx != nil && e.runCtx.Err() != nil {
		return false, "run_canceled"
	}
	if e.epoch != epoch {
		return false, "epoch_changed"
	}
	return true, ""
}
