package controller

import (
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// Retries is the controller's retry policy: how long a failed unit waits
// before it is launched again, and its retry budget, the charged failures
// after which the controller gives it up (planning.AttemptsExhausted;
// planning.UnitAttempts by default). The controller is its only owner; the
// count of the fleet's recoverable instances reads the budget through it,
// and the units node replacement moved back (ReturnedRanks), which the
// controller recovers on their node as it retries a failed one.
type Retries struct{ c *Controller }

// Retries is the controller's retry policy.
func (c *Controller) Retries() Retries { return Retries{c} }

// Set overrides the failed-instance retry backoff and attempt cap (used by
// tests to exercise the bound quickly).
func (r Retries) Set(backoff time.Duration, maxAttempts int) {
	r.c.retryBackoff = backoff
	r.c.maxAttempts.Store(int64(maxAttempts))
}

// MaxAttempts is the retry budget the controller recovers a unit's failed
// attempts with: planning.UnitAttempts, or what Set set.
func (r Retries) MaxAttempts() int { return r.c.attemptCap() }

// attemptCap is the retry budget (Retries.MaxAttempts).
func (c *Controller) attemptCap() int { return int(c.maxAttempts.Load()) }

// ReturnedRanks are the ranks node replacement moved back to their
// returning node and the controller starts there again, past a scheduling
// hold, until their unit runs there (nodeFailover.returnedTo), as of its
// last pass of each deployment: store.RecoveryRule.Returned.
func (r Retries) ReturnedRanks() []store.ReturnedRank { return r.c.failover.returnedRanks() }
