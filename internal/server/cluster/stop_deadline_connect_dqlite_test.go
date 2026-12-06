//go:build linux && dqlite

package cluster

import (
	"context"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// leaderlessConnector connects as go-dqlite's connector does when no leader
// can be found: it retries, sleeping 100 ms and up to 1 s between attempts
// without watching its context, and gives up only when the context has ended
// (internal/protocol Connector.Connect).
type leaderlessConnector struct{ attempts chan struct{} }

var errLeaderless = errors.New("no available dqlite leader server found")

func (c leaderlessConnector) Connect(ctx context.Context) (driver.Conn, error) {
	backoff := 100 * time.Millisecond
	for {
		select {
		case c.attempts <- struct{}{}:
		default:
		}
		if ctx.Err() != nil {
			return nil, errLeaderless
		}
		time.Sleep(backoff)
		if backoff *= 2; backoff > time.Second {
			backoff = time.Second
		}
	}
}

func (leaderlessConnector) Driver() driver.Driver { return nil }

// stopGrace is the leader search the tests give a wait past the deadline.
const stopGrace = 200 * time.Millisecond

// A read already waiting in the native pool's leader search, with a context
// that never ends (one begun before the stop), returns once the stop reaches
// the deadline, with ErrStopNotSent joined to the client's own error. Before
// that nothing cuts it.
func TestBoundConnectsForStopEndsALeaderSearchAlreadyWaiting(t *testing.T) {
	for _, writer := range []bool{false, true} {
		connector := leaderlessConnector{attempts: make(chan struct{}, 1)}
		pool := openTransactionSQL(connector, writer)
		pool.Driver().(*transactionSQLConnector).stop.grace = stopGrace
		done := make(chan error, 1)
		go func() {
			rows, err := pool.QueryContext(context.Background(), "SELECT 1")
			if err == nil {
				_ = rows.Close()
			}
			done <- err
		}()
		select {
		case <-connector.attempts:
		case <-time.After(5 * time.Second):
			t.Fatal("the read did not reach the leader search")
		}
		select {
		case err := <-done:
			t.Fatalf("a leader search without a leader returned before the stop: %v", err)
		case <-time.After(1500 * time.Millisecond):
		}
		deadline := time.Now().Add(300 * time.Millisecond)
		BoundConnectsForStop(pool, deadline)
		select {
		case err := <-done:
			if !errors.Is(err, ErrStopNotSent) || !errors.Is(err, errLeaderless) {
				t.Fatalf("the cut search returned %v, want ErrStopNotSent and the client's error", err)
			}
			if time.Now().Before(deadline) {
				t.Fatal("the search was cut before the deadline")
			}
		case <-time.After(time.Until(deadline) + 3*time.Second):
			t.Fatal("the leader search waiting when the stop began did not end at the deadline")
		}
		_ = pool.Close()
	}
}

// A write queued behind the writer admission, once a leader search has found
// no leader (the writer ahead may be the one still searching), is given up
// by the stop as a search is, with ErrStopNotSent; it never took the writer.
func TestBoundConnectsForStopEndsAWriteQueuedForTheWriter(t *testing.T) {
	pool := openTransactionSQL(leaderlessConnector{attempts: make(chan struct{}, 1)}, true)
	defer pool.Close()
	owner := pool.Driver().(*transactionSQLConnector)
	owner.stop.grace, owner.stop.retry = stopGrace, stopGrace
	owner.writer <- struct{}{} // the writer ahead holds the admission
	done := make(chan error, 1)
	go func() {
		tx, err := BeginWriterTransaction(context.Background(), pool, nil)
		if err == nil {
			_ = tx.Rollback()
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("a queued write returned before the stop: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	deadline := time.Now().Add(200 * time.Millisecond)
	BoundConnectsForStop(pool, deadline)
	// The writer ahead is the one searching; its search finds no leader.
	if _, err := owner.Connect(context.Background()); !errors.Is(err, ErrStopNotSent) {
		t.Fatalf("the leader search of the writer ahead returned %v, want ErrStopNotSent", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrStopNotSent) {
			t.Fatalf("the queued write returned %v, want ErrStopNotSent", err)
		}
		if time.Now().Before(deadline) {
			t.Fatal("the queued write was cut before the deadline")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the queued write did not end once no leader was found")
	}
	if len(owner.writer) != 1 {
		t.Fatal("the cut write took or released the writer it never held")
	}
}

// answeringConnector answers every leader search at once, as go-dqlite does
// with a leader, and counts the searches that reached it.
type answeringConnector struct{ searches *atomic.Int64 }

var errAnswered = errors.New("a leader answered")

func (c answeringConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if ctx.Err() != nil {
		return nil, errLeaderless
	}
	c.searches.Add(1)
	return nil, errAnswered
}

func (answeringConnector) Driver() driver.Driver { return nil }

// With a leader, past the deadline, a write queued behind a writer that is
// only slow (it holds the admission past the grace, as one commit on slow
// storage does) is not cut: it takes the writer when the slow one is done.
// Nothing then concludes there is no leader: every later write takes the
// free writer, and a leader search reaches the leader.
func TestBoundConnectsForStopKeepsAWriteQueuedBehindASlowWriterWithALeader(t *testing.T) {
	searches := &atomic.Int64{}
	pool := openTransactionSQL(answeringConnector{searches: searches}, true)
	defer pool.Close()
	owner := pool.Driver().(*transactionSQLConnector)
	owner.stop.grace, owner.stop.retry = stopGrace, stopGrace
	BoundConnectsForStop(pool, time.Now().Add(-time.Minute))
	owner.writer <- struct{}{} // a slow writer on the leader
	go func() { time.Sleep(stopGrace + 300*time.Millisecond); <-owner.writer }()
	release, err := owner.acquireWriter(context.Background())
	if err != nil {
		t.Fatalf("a write queued behind a slow writer with a leader was cut: %v", err)
	}
	release()
	if owner.stop.leaderless.Load() {
		t.Fatal("a queue wait concluded there is no leader")
	}
	cut := 0
	for range 200 {
		release, err := owner.acquireWriter(context.Background())
		if err != nil {
			cut++
			continue
		}
		release()
	}
	if cut != 0 {
		t.Fatalf("%d of 200 writes with a free writer were cut", cut)
	}
	if _, err := owner.Connect(context.Background()); !errors.Is(err, errAnswered) || searches.Load() != 1 {
		t.Fatalf("a leader search with a leader returned %v after %d searches, want the leader's answer", err, searches.Load())
	}
}

// After a leader search found no leader, a later search still asks: when a
// leader answers, the search returns its answer, not ErrStopNotSent, and the
// stop no longer takes the cluster for leaderless.
func TestBoundConnectsForStopStillAsksForALeaderAfterOneSearchFoundNone(t *testing.T) {
	searches := &atomic.Int64{}
	pool := openTransactionSQL(answeringConnector{searches: searches}, true)
	defer pool.Close()
	owner := pool.Driver().(*transactionSQLConnector)
	owner.stop.grace, owner.stop.retry = stopGrace, stopGrace
	BoundConnectsForStop(pool, time.Now().Add(-time.Minute))
	owner.stop.leaderless.Store(true) // an earlier search found no leader
	_, err := owner.Connect(context.Background())
	if errors.Is(err, ErrStopNotSent) || !errors.Is(err, errAnswered) || searches.Load() != 1 {
		t.Fatalf("a search after one found no leader returned %v after %d searches, want it to ask and get the leader's answer", err, searches.Load())
	}
}
