package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
	"time"
)

// Nothing is cut before the stop; the first deadline is the one kept; a
// call waiting when the stop began is cut at the deadline, with the
// deadline as its cause; release ends a bound whose call returned, so the
// stop does not reach it; a call begun after the deadline is cut at once.
func TestStopDeadline(t *testing.T) {
	var none *StopDeadline
	ctx, release := none.Bound(t.Context())
	release()
	if ctx != t.Context() || none.BoundWhileStopping(ctx) != ctx || none.Passed(ctx) {
		t.Fatal("a nil deadline bounds a call")
	}
	none.Begin(time.Now())

	var d StopDeadline
	if got := d.BoundWhileStopping(t.Context()); got != t.Context() {
		t.Fatal("a read before the stop is bounded")
	}
	waiting, releaseWaiting := d.Bound(context.Background())
	returned, releaseReturned := d.Bound(context.Background())
	releaseReturned()
	if !errors.Is(context.Cause(returned), context.Canceled) || d.Passed(returned) {
		t.Fatalf("a released bound: cause %v", context.Cause(returned))
	}
	began := time.Now()
	d.Begin(began.Add(200 * time.Millisecond))
	d.Begin(began.Add(time.Hour)) // a second stop keeps the first deadline
	reading := d.BoundWhileStopping(context.Background())
	select {
	case <-waiting.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("a call waiting when the stop began was not cut at the deadline")
	}
	if took := time.Since(began); took < 150*time.Millisecond {
		t.Fatalf("cut after %s, before the deadline", took)
	}
	releaseWaiting()
	if !d.Passed(waiting) || !errors.Is(context.Cause(waiting), ErrStopDeadline) {
		t.Fatalf("cut with %v, want ErrStopDeadline", context.Cause(waiting))
	}
	select {
	case <-reading.Done():
	case <-time.After(time.Second):
		t.Fatal("a read begun during the stop was not cut at the deadline")
	}
	if d.Passed(returned) {
		t.Fatal("the stop reached a call that had returned")
	}
	late, releaseLate := d.Bound(context.Background())
	defer releaseLate()
	if !d.Passed(late) {
		t.Fatal("a call begun after the deadline was not cut at once")
	}
	if read := d.BoundWhileStopping(context.Background()); !d.Passed(read) {
		t.Fatal("a read begun after the deadline was not cut at once")
	}
}

// The caller's own cancellation stays the caller's: the bound ends with it
// and does not report the deadline.
func TestStopDeadlineKeepsTheCallersCancellation(t *testing.T) {
	var d StopDeadline
	d.Begin(time.Now().Add(time.Hour))
	parent, cancel := context.WithCancel(context.Background())
	bounded, release := d.Bound(parent)
	defer release()
	reading := d.BoundWhileStopping(parent)
	cancel()
	for _, ctx := range []context.Context{bounded, reading} {
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("the caller's cancellation did not end the bound")
		}
		if d.Passed(ctx) || !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatalf("a cancelled call reported %v (passed %t)", context.Cause(ctx), d.Passed(ctx))
		}
	}
}

// A pool that is not native has no connect to bound and is left as it is.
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
