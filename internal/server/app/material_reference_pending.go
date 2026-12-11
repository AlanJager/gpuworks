//go:build linux && dqlite

package app

import (
	"slices"
	"strconv"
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

// unmanagedTokenizerRunsObserved reports the server-origin benchmark runs one
// full pass found whose tokenizer file reference is not of the managed shape
// (benchrun.ManagedTokenizerRef). They were written before the create
// endpoint refused such a reference; they are not material and close
// nothing, so this line is how an operator learns of them. One that is still
// queued or admitted reads the path on whichever leader executes it (ADR
// 0095, addendum of 2026-12-05, decision 10).
func (a *App) unmanagedTokenizerRunsObserved(now time.Time, runs []uint) {
	report, ended, since := a.unmanagedTokenizerRuns.observe(now, len(runs))
	if a.log == nil {
		return
	}
	if ended {
		a.log.Info("no benchmark run names an unmanaged server tokenizer file any more", "was_present_for", now.Sub(since).Round(time.Second).String())
		return
	}
	if report {
		a.log.Warn("benchmark runs name a server tokenizer file that is not a managed upload or fetch; it is not replicated, and a run that still executes reads it from the leader's own disk",
			"runs", len(runs), "example_run_id", strconv.FormatUint(uint64(slices.Min(runs)), 10), "present_for", now.Sub(since).Round(time.Second).String())
	}
}

// materialUnstableObserved reports the files of this member that differed
// from its publication and kept changing for materialUnstablePasses
// self-checks in a row: they are neither published nor judged while they
// change, so this line is how an operator learns of them (ADR 0148
// decision 3).
func (a *App) materialUnstableObserved(now time.Time, unstable int) {
	report, ended, since := a.materialUnstable.observe(now, unstable)
	if a.log == nil {
		return
	}
	if ended {
		a.log.Info("this member's material files are stable again", "were_unstable_for", now.Sub(since).Round(time.Second).String())
		return
	}
	if report {
		a.log.Warn("this member's material files keep changing between passes; they are not published until they settle",
			"files", unstable, "unstable_for", now.Sub(since).Round(time.Second).String())
	}
}

// materialRowFaultsObserved reports the replicated rows one full pass left
// out for what the row alone says (material_rows.go): their count and the
// first of them, with its class, row and reason. They close nothing, every
// member reads the same rows, and this line is how an operator learns of
// them (ADR 0095 decision 12).
func (a *App) materialRowFaultsObserved(now time.Time, faults []MaterialRowFault) {
	report, ended, since := a.materialRowFaults.observe(now, len(faults))
	if a.log == nil {
		return
	}
	if ended {
		a.log.Info("no replicated row names material in a shape no member can hold any more", "was_present_for", now.Sub(since).Round(time.Second).String())
		return
	}
	if report {
		first := faults[0]
		a.log.Warn("replicated rows name material in a shape no member can hold; they are left out of the material and close no member",
			"rows", len(faults), "example_class", string(first.Class), "example_row", first.Row, "example_reason", first.Reason,
			"present_for", now.Sub(since).Round(time.Second).String())
	}
}
