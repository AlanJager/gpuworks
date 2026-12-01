//go:build linux && dqlite

package app

import (
	"slices"
	"sync"
	"time"
)

// materialReferencePendingNotice follows a run of full passes that found
// database references this member has not received yet. Such a reference is
// pending replication, not a verdict (ADR 0095), so nothing else reports it:
// a source that never publishes would otherwise stay pending unseen.
type materialReferencePendingNotice struct {
	mu       sync.Mutex
	since    time.Time
	reported time.Time
}

// observe records one pass's pending count and says whether to report now:
// at the start of a run, then at most once per materialPendingReportEvery.
func (n *materialReferencePendingNotice) observe(now time.Time, pending int) (report, ended bool, since time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if pending == 0 {
		ended, since = !n.reported.IsZero(), n.since
		n.since, n.reported = time.Time{}, time.Time{}
		return false, ended, since
	}
	if n.since.IsZero() {
		n.since = now
	}
	if !n.reported.IsZero() && now.Sub(n.reported) < materialPendingReportEvery {
		return false, false, n.since
	}
	n.reported = now
	return true, false, n.since
}

// materialReferencesPendingObserved reports the references one full pass
// found pending, with their count and one path.
func (a *App) materialReferencesPendingObserved(now time.Time, pending []string) {
	report, ended, since := a.materialReferencesPending.observe(now, len(pending))
	if a.log == nil {
		return
	}
	if ended {
		a.log.Info("cluster material references are no longer pending", "was_pending_for", now.Sub(since).Round(time.Second).String())
		return
	}
	if report {
		a.log.Warn("cluster material references are pending replication; no member has published their bytes to this member yet",
			"pending", len(pending), "example", slices.Min(pending), "pending_for", now.Sub(since).Round(time.Second).String())
	}
}
