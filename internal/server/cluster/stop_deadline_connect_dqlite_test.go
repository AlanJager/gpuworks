//go:build linux && dqlite

package cluster

import (
	"context"
	"database/sql/driver"
	"errors"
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

// A write queued behind the writer admission, which the writer ahead may hold
// while it waits for a leader, is given up by the stop as a leader search is,
// with ErrStopNotSent; it never took the writer.
func TestBoundConnectsForStopEndsAWriteQueuedForTheWriter(t *testing.T) {
	pool := openTransactionSQL(leaderlessConnector{attempts: make(chan struct{}, 1)}, true)
	defer pool.Close()
	owner := pool.Driver().(*transactionSQLConnector)
	owner.stop.grace = stopGrace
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
	select {
	case err := <-done:
		if !errors.Is(err, ErrStopNotSent) {
			t.Fatalf("the queued write returned %v, want ErrStopNotSent", err)
		}
		if time.Now().Before(deadline) {
			t.Fatal("the queued write was cut before the deadline")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the queued write did not end at the deadline")
	}
	if len(owner.writer) != 1 {
		t.Fatal("the cut write took or released the writer it never held")
	}
}
