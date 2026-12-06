package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
	"time"
)

// waitEnds waits for a wait's context to end, reporting how long it took,
// or fails after bound.
func waitEnds(t *testing.T, ctx context.Context, bound time.Duration) time.Duration {
	t.Helper()
	began := time.Now()
	select {
	case <-ctx.Done():
		return time.Since(began)
	case <-time.After(bound):
		t.Fatalf("the wait did not end within %s", bound)
		return 0
	}
}

func stillWaiting(t *testing.T, ctx context.Context, for_ time.Duration, what string) {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatalf("%s was cut: %v", what, context.Cause(ctx))
	case <-time.After(for_):
	}
}

// Nothing is cut without a deadline or before the stop begins.
func TestStopDeadlineCutsNothingBeforeTheStop(t *testing.T) {
	var none *StopDeadline
	ctx, release, cut := none.boundLeaderWait(t.Context(), true)
	release()
	if ctx != t.Context() || cut() || none.Begun() {
		t.Fatal("a nil deadline bounds a wait")
	}
	none.Begin(time.Now())

	d := &StopDeadline{grace: 50 * time.Millisecond}
	waiting, release, cut := d.boundLeaderWait(context.Background(), true)
	defer release()
	stillWaiting(t, waiting, 300*time.Millisecond, "a wait before the stop")
	if cut() || d.Begun() {
		t.Fatal("a wait before the stop is reported cut")
	}
}

// A wait for a leader that began before the stop ends at the deadline when
// it has by then waited the grace, with the stop as its cause; the first
// deadline is the one kept.
func TestStopDeadlineCutsAWaitThatBeganBeforeTheStopAtTheDeadline(t *testing.T) {
	d := &StopDeadline{grace: 50 * time.Millisecond}
	waiting, release, cut := d.boundLeaderWait(context.Background(), true)
	defer release()
	time.Sleep(100 * time.Millisecond) // past the grace already
	deadline := time.Now().Add(300 * time.Millisecond)
	d.Begin(deadline)
	d.Begin(deadline.Add(time.Hour)) // a second stop keeps the first deadline
	waitEnds(t, waiting, 3*time.Second)
	if time.Now().Before(deadline) {
		t.Fatal("the wait was cut before the deadline")
	}
	if !cut() || !errors.Is(context.Cause(waiting), errStopCut) {
		t.Fatalf("cut with %v, want the stop", context.Cause(waiting))
	}
}

// A leader search that begins after the deadline is not cut at once: it gets
// the grace, in which a leader being elected can still be found. Once one
// has been cut (no leader for the grace past the deadline), a later search
// still asks for the retry, not the whole grace, and is then cut.
func TestStopDeadlineGivesASearchAfterTheDeadlineTheGraceThenTheRetry(t *testing.T) {
	grace, retry := 400*time.Millisecond, 150*time.Millisecond
	d := &StopDeadline{grace: grace, retry: retry}
	d.Begin(time.Now().Add(-time.Second))

	first, releaseFirst, cutFirst := d.boundLeaderWait(context.Background(), true)
	defer releaseFirst()
	stillWaiting(t, first, grace/2, "a search begun after the deadline, within its grace")
	if took := waitEnds(t, first, 3*time.Second); took < grace/4 {
		t.Fatalf("the search ended %s after its grace's middle", took)
	}
	if !cutFirst() || !d.leaderless.Load() {
		t.Fatal("a search past its grace was not reported cut, or did not record that there is no leader")
	}

	later, releaseLater, cutLater := d.boundLeaderWait(context.Background(), true)
	defer releaseLater()
	stillWaiting(t, later, retry/3, "a search after one was cut, within its retry")
	if took := waitEnds(t, later, time.Second); took > retry+2*stopPoll || !cutLater() {
		t.Fatalf("a search after one was cut took %s more (cut %t), want its retry", took, cutLater())
	}
}

// A wait in the writer admission queue is never cut, however long, while no
// leader search has found the cluster without a leader: the writer ahead may
// be slow on a leader that is there. Cut or not, it never records that there
// is no leader. Once a search has, a queue wait gets the retry and is cut.
func TestStopDeadlineCutsAQueueWaitOnlyOnceASearchFoundNoLeader(t *testing.T) {
	grace, retry := 100*time.Millisecond, 100*time.Millisecond
	d := &StopDeadline{grace: grace, retry: retry}
	d.Begin(time.Now().Add(-time.Second))

	queued, releaseQueued, cutQueued := d.boundLeaderWait(context.Background(), false)
	stillWaiting(t, queued, grace+4*stopPoll, "a queue wait with no search having failed")
	releaseQueued()
	if cutQueued() || d.leaderless.Load() {
		t.Fatal("a queue wait was cut, or concluded there is no leader")
	}

	search, releaseSearch, _ := d.boundLeaderWait(context.Background(), true)
	waitEnds(t, search, 3*time.Second)
	releaseSearch()
	queued, releaseQueued, cutQueued = d.boundLeaderWait(context.Background(), false)
	defer releaseQueued()
	if took := waitEnds(t, queued, time.Second); took > retry+2*stopPoll || !cutQueued() {
		t.Fatalf("a queue wait after a failed search took %s (cut %t), want its retry", took, cutQueued())
	}
}

// A wait that ended before it was cut is not reported cut, and the caller's
// own cancellation stays the caller's.
func TestStopDeadlineKeepsTheCallersEnds(t *testing.T) {
	d := &StopDeadline{grace: 50 * time.Millisecond}
	d.Begin(time.Now().Add(200 * time.Millisecond))

	returned, release, cut := d.boundLeaderWait(context.Background(), true)
	release()
	time.Sleep(400 * time.Millisecond)
	if cut() || errors.Is(context.Cause(returned), errStopCut) {
		t.Fatal("the stop reached a wait that had ended")
	}

	parent, cancel := context.WithCancel(context.Background())
	waiting, release, cut := d.boundLeaderWait(parent, true)
	defer release()
	cancel()
	waitEnds(t, waiting, time.Second)
	if cut() || !errors.Is(waiting.Err(), context.Canceled) {
		t.Fatalf("a cancelled wait reported %v (cut %t)", context.Cause(waiting), cut())
	}
}

// The grace is the longest a follower of this process's tier waits before it
// campaigns, the retry the shortest: a wait shorter than the grace may still
// meet a new leader, and the retry still reaches one that is there.
func TestStopDeadlineGraceAndRetryAreTheElectionTimers(t *testing.T) {
	shortest, longest := ProcessStorageTier().ElectionTimer()
	if got := leaderSearchGrace(); got != longest || got <= 0 {
		t.Fatalf("grace %s, want the longest election timer %s", got, longest)
	}
	if got := leaderRetry(); got != shortest || got <= 0 {
		t.Fatalf("retry %s, want the shortest election timer %s", got, shortest)
	}
}

// A pool that is not native has no wait for a leader and is left as it is.
func TestBoundConnectsForStopLeavesAnotherPoolAlone(t *testing.T) {
	BoundConnectsForStop(nil, time.Now())
	pool := sql.OpenDB(noConnector{})
	defer pool.Close()
	BoundConnectsForStop(pool, time.Now())
}

// noConnector is a pool that is not native: it never connects.
type noConnector struct{}

func (noConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, errors.New("no database")
}
func (noConnector) Driver() driver.Driver { return nil }
