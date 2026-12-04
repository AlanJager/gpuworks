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
	ctx, release, cut := none.boundLeaderWait(t.Context())
	release()
	if ctx != t.Context() || cut() || none.Begun() {
		t.Fatal("a nil deadline bounds a wait")
	}
	none.Begin(time.Now())

	d := &StopDeadline{grace: 50 * time.Millisecond}
	waiting, release, cut := d.boundLeaderWait(context.Background())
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
	waiting, release, cut := d.boundLeaderWait(context.Background())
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

// A wait that begins after the deadline is not cut at once: it gets the
// grace, in which a leader being elected can still be found. Only once a
// wait has been cut (no leader for the grace past the deadline) is every
// later wait cut at once.
func TestStopDeadlineGivesAWaitAfterTheDeadlineTheGraceUntilOneIsCut(t *testing.T) {
	grace := 400 * time.Millisecond
	d := &StopDeadline{grace: grace}
	d.Begin(time.Now().Add(-time.Second))

	first, releaseFirst, cutFirst := d.boundLeaderWait(context.Background())
	defer releaseFirst()
	stillWaiting(t, first, grace/2, "a wait begun after the deadline, within its grace")
	if took := waitEnds(t, first, 3*time.Second); took < grace/4 {
		t.Fatalf("the wait ended %s after its grace's middle", took)
	}
	if !cutFirst() {
		t.Fatal("a wait past its grace was not reported cut")
	}

	later, releaseLater, cutLater := d.boundLeaderWait(context.Background())
	defer releaseLater()
	if took := waitEnds(t, later, time.Second); took > 2*stopPoll || !cutLater() {
		t.Fatalf("a wait after one was cut took %s (cut %t), want at once", took, cutLater())
	}
}

// A wait that ended before it was cut is not reported cut, and the caller's
// own cancellation stays the caller's.
func TestStopDeadlineKeepsTheCallersEnds(t *testing.T) {
	d := &StopDeadline{grace: 50 * time.Millisecond}
	d.Begin(time.Now().Add(200 * time.Millisecond))

	returned, release, cut := d.boundLeaderWait(context.Background())
	release()
	time.Sleep(400 * time.Millisecond)
	if cut() || errors.Is(context.Cause(returned), errStopCut) {
		t.Fatal("the stop reached a wait that had ended")
	}

	parent, cancel := context.WithCancel(context.Background())
	waiting, release, cut := d.boundLeaderWait(parent)
	defer release()
	cancel()
	waitEnds(t, waiting, time.Second)
	if cut() || !errors.Is(waiting.Err(), context.Canceled) {
		t.Fatalf("a cancelled wait reported %v (cut %t)", context.Cause(waiting), cut())
	}
}

// The grace is the longest a follower of this process's tier waits before it
// campaigns: a wait shorter than that may still meet a new leader.
func TestStopDeadlineGraceIsTheLongestElectionTimer(t *testing.T) {
	_, longest := ProcessStorageTier().ElectionTimer()
	if got := leaderSearchGrace(); got != longest || got <= 0 {
		t.Fatalf("grace %s, want the longest election timer %s", got, longest)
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
