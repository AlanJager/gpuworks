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

// A call already waiting in the native pool's connect for a leader, with a
// context that never ends (a read begun before the stop), returns at the
// stop's deadline with the connector's error once the stop bounds the pool's
// connects. Before that nothing cuts it.
func TestBoundConnectsForStopEndsAConnectAlreadyWaiting(t *testing.T) {
	for _, writer := range []bool{false, true} {
		connector := leaderlessConnector{attempts: make(chan struct{}, 1)}
		pool := openTransactionSQL(connector, writer)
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
			t.Fatal("the read did not reach the connect")
		}
		select {
		case err := <-done:
			t.Fatalf("a connect without a leader returned before the stop: %v", err)
		case <-time.After(1500 * time.Millisecond):
		}
		deadline := time.Now().Add(300 * time.Millisecond)
		BoundConnectsForStop(pool, deadline)
		select {
		case err := <-done:
			if !errors.Is(err, errLeaderless) {
				t.Fatalf("the cut connect returned %v, want the connector's error", err)
			}
			if time.Now().Before(deadline) {
				t.Fatal("the connect was cut before the deadline")
			}
		case <-time.After(time.Until(deadline) + 3*time.Second):
			t.Fatal("the connect waiting when the stop began did not end at the deadline")
		}
		_ = pool.Close()
	}
}
