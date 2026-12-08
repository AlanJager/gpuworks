package app

import (
	"context"

	"gpuworks.ai/gpuworks/internal/server/countlimit"
	"gpuworks.ai/gpuworks/internal/server/leaderterm"
	"gpuworks.ai/gpuworks/internal/server/planning"
)

// countLimits is the server's one counter of what each tenant holds of the
// dimensions a count limit counts (ADR 0102 decision 2), made the first
// time it is asked for (New, for the controller's launch gate). The limits
// are pushed state's, read with one atomic load each time; before the
// extensions start, and without pushed state, there are none, and the
// counter reads nothing.
func (a *App) countLimits() *countlimit.Counter {
	if a.counts == nil {
		a.counts = countlimit.New(countlimit.Config{
			Limits: a.pushedCountLimits,
			Read:   func(context.Context) (map[uint]countlimit.Usage, error) { return planning.CountLimitUsage(a.store) },
			// The instance and deployment rows are what the usage is
			// counted from; their topics' generations move with every
			// change of them.
			Changed: func() uint64 { return a.bus.Generation("instance") + a.bus.Generation("deployment") },
			Log:     a.log.With("component", "count_limits"),
		})
	}
	return a.counts
}

// pushedCountLimits are the count limits pushed state holds now; nil
// before the extensions started or while no row is in force.
func (a *App) pushedCountLimits() *countlimit.Limits {
	if a.ext == nil {
		return nil
	}
	if state := a.ext.state.Load(); state != nil {
		return state.CountLimits()
	}
	return nil
}

// startCountLimits counts the usage once before the controller places
// anything, when a limit is in force at start (ADR 0102 decision 2), and
// adds the counter's service, which counts again at most once a second
// while a limit is in force, when this process's bus moved, and at least
// once a minute (countlimit.DefaultMaxAge), since the bus does not carry
// the other members' writes. Every member counts for itself: the API on
// any member judges writes against it, and it only reads the store. A
// failed first count is logged and not fatal: until a count succeeds a
// launch of a limited tenant waits, and no write is refused on nothing.
func (set *extensionSet) startCountLimits(a *App) {
	if set.state.Load() == nil {
		return
	}
	counter := a.countLimits()
	if err := counter.Rebuild(context.Background()); err != nil {
		a.log.Warn("count the usage the count limits are judged on", "err", err)
	}
	set.services = append(set.services, leaderterm.Every("count_limits",
		"each member judges the deployment writes it serves against what the tenants hold, reading the store when its own bus moves and at least once a minute for the other members' writes; it only reads", counter.Run))
}
