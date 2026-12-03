//go:build linux && dqlite

package app

import (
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
// The rule is the proof's readyAt on the current result, so a member state
// snapshot carrying the proof's validity can answer the same without this
// gate.
func (g *businessHandlerGate) serveReadiness(w http.ResponseWriter, r *http.Request, active *businessHandler, handler http.Handler, started time.Time) {
	eligibility := g.materialEligibility.Load()
	epoch := eligibility.readinessEpoch()
	if g.materialRequired.Load() {
		if ready, reason, remaining := eligibility.readiness(); !ready {
			g.refuse(w, r, reason)
			g.logReadinessRejection(r, "before_read", reason, started, remaining, eligibility.readinessMargin())
			return
		}
	}
	// The business read can outlast this handler's admission. Buffer only
	// this fixed response; a successful read is published after a final
	// generation and proof check. The read is never repeated, and ordinary
	// in-flight business keeps its existing lifecycle.
	response := &capturingResponse{}
	handler.ServeHTTP(response, r)
	if current, reason := g.readinessCurrent(r, active, eligibility, epoch); !current {
		g.refuse(w, r, reason)
		g.logReadinessRejection(r, "post_sql", reason, started, 0, 0)
		return
	}
	if g.materialRequired.Load() {
		// The read may have crossed the margin: an entry should stop choosing
		// this member before its business closes.
		if ready, reason, remaining := eligibility.readiness(); !ready {
			g.refuse(w, r, reason)
			g.logReadinessRejection(r, "final_publish", reason, started, remaining, eligibility.readinessMargin())
			return
		}
	}
	response.replay(w)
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
	valid, reason, _ := eligibility.eligibleForResult(0)
	return valid, reason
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
	if e.epoch != epoch {
		return false, "epoch_changed"
	}
	if e.stopped {
		return false, "stopped"
	}
	if e.runCtx != nil && e.runCtx.Err() != nil {
		return false, "run_canceled"
	}
	return true, ""
}
