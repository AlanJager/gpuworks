package controller

import "time"

// Retries is the controller's retry policy: how long a failed unit waits
// before it is launched again, and its retry budget, the charged failures
// after which the controller gives it up (planning.AttemptsExhausted;
// planning.UnitAttempts by default). The controller is its only owner; the
// count of the fleet's recoverable instances reads the budget through it.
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
