package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// memberWithDqliteWrites is a replicated Store whose normal pool, the one
// every write takes, connects as go-dqlite does (localOnlyDqliteConnector):
// at once while a leader can be reached, and without a majority not until its
// context ends. No connection is kept idle, so each write connects, as one
// does once the member's last connection to the leader has failed.
func memberWithDqliteWrites(t *testing.T) (*Store, *localOnlyDqliteConnector, *sql.DB) {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "member.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	scheduling, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scheduling.Close() })
	conn := &localOnlyDqliteConnector{dsn: dsn, drv: scheduling.Driver(), stop: make(chan struct{}), leader: true}
	normal := sql.OpenDB(conn)
	normal.SetMaxOpenConns(1)
	normal.SetMaxIdleConns(0)
	t.Cleanup(func() {
		close(conn.stop)
		_ = normal.Close()
	})
	st, err := OpenReplicated(t.Context(), normal, scheduling, bus.New(), RuntimeBackend{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.db.AutoMigrate(&Setting{}); err != nil {
		t.Fatal(err)
	}
	return st, conn, scheduling
}

// writeSetting writes one setting through the Store's normal pool, as the
// stop's own writes do: a statement outside a transaction (inTx false) or a
// transaction, with the context ctx.
func writeSetting(ctx context.Context, st *Store, key string, inTx bool) error {
	if !inTx {
		return st.db.WithContext(ctx).Exec("INSERT INTO settings (key, value) VALUES (?, ?)", key, `"v"`).Error
	}
	return st.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return tx.Create(&Setting{Key: key, Value: `"v"`}).Error
	})
}

// running starts write and returns its result channel.
func running(write func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- write() }()
	return done
}

func within(t *testing.T, what string, done <-chan error, bound time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(bound):
		t.Fatalf("%s did not return within %s", what, bound)
		return nil
	}
}

// Without a majority a write waits for a leader until its context ends.
// Before the stop nothing cuts it. Once the stop's deadline is set, a write
// already waiting and one begun after it, in a transaction or not, end at the
// deadline (within the connector's one-second backoff) with
// ErrStopWriteNotMade; one begun after the deadline ends at once. Nothing is
// written.
func TestAStoppingMembersWritesWithoutAMajorityEndAtTheStopDeadline(t *testing.T) {
	for _, inTx := range []bool{false, true} {
		name := "statement"
		if inTx {
			name = "transaction"
		}
		t.Run(name, func(t *testing.T) {
			st, conn, file := memberWithDqliteWrites(t)
			conn.setLeader(false)
			before := running(func() error { return writeSetting(context.Background(), st, "before", inTx) })
			select {
			case err := <-before:
				t.Fatalf("a write without a leader returned before any stop: %v", err)
			case <-time.After(1500 * time.Millisecond):
			}

			deadline := time.Now().Add(time.Second)
			st.BoundForStop(deadline)
			after := running(func() error { return writeSetting(context.Background(), st, "after", inTx) })
			for what, done := range map[string]<-chan error{"the write waiting when the stop began": before, "the write begun during the stop": after} {
				err := within(t, what, done, time.Until(deadline)+2*time.Second)
				if !errors.Is(err, ErrStopWriteNotMade) {
					t.Fatalf("%s returned %v, want ErrStopWriteNotMade", what, err)
				}
				if time.Now().Before(deadline) {
					t.Fatalf("%s was cut before the stop's deadline", what)
				}
			}

			began := time.Now()
			err := writeSetting(context.Background(), st, "late", inTx)
			if !errors.Is(err, ErrStopWriteNotMade) {
				t.Fatalf("a write begun after the deadline returned %v, want ErrStopWriteNotMade", err)
			}
			if took := time.Since(began); took > 500*time.Millisecond {
				t.Fatalf("a write begun after the deadline waited %s", took)
			}

			// Read the file itself: the Store's own pools are past the deadline.
			var n int64
			if err := file.QueryRow("SELECT count(*) FROM settings").Scan(&n); err != nil || n != 0 {
				t.Fatalf("settings written by writes that were not made: %d (%v)", n, err)
			}
		})
	}
}

// The caller's own cancellation during the stop is the caller's: the write
// ends with it, not with ErrStopWriteNotMade, and long before the deadline.
func TestAStoppingMembersWriteCancelledByItsCallerIsNotMarkedAsCutByTheStop(t *testing.T) {
	st, conn, _ := memberWithDqliteWrites(t)
	conn.setLeader(false)
	st.BoundForStop(time.Now().Add(time.Minute))
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	err := within(t, "the cancelled write", running(func() error { return writeSetting(ctx, st, "k", true) }), 3*time.Second)
	if err == nil {
		t.Fatal("a write without a leader whose caller gave up succeeded")
	}
	if errors.Is(err, ErrStopWriteNotMade) {
		t.Fatalf("the caller's cancellation was reported as the stop's: %v", err)
	}
}

// With a majority the stop changes nothing a write returns: one that commits
// commits, and one the database refuses returns the database's error, not
// ErrStopWriteNotMade. Reads during the stop answer.
func TestAStoppingMembersWritesWithAMajorityAreMadeAndKeepTheirOwnErrors(t *testing.T) {
	st, _, _ := memberWithDqliteWrites(t)
	st.BoundForStop(time.Now().Add(time.Minute))
	for _, inTx := range []bool{false, true} {
		if err := writeSetting(t.Context(), st, map[bool]string{false: "a", true: "b"}[inTx], inTx); err != nil {
			t.Fatalf("a write with a majority during the stop (transaction %t): %v", inTx, err)
		}
	}
	for _, inTx := range []bool{false, true} {
		err := writeSetting(t.Context(), st, "a", inTx)
		if err == nil {
			t.Fatalf("a duplicate key was written (transaction %t)", inTx)
		}
		if errors.Is(err, ErrStopWriteNotMade) {
			t.Fatalf("the database's refusal was reported as the stop's (transaction %t): %v", inTx, err)
		}
	}
	var keys []string
	if err := st.db.Model(&Setting{}).Order("key").Pluck("key", &keys).Error; err != nil || len(keys) != 2 || keys[0] != "a" || keys[1] != "b" {
		t.Fatalf("settings read during the stop: %v (%v)", keys, err)
	}
}

// A read begun during the stop without a majority ends at the deadline too.
func TestAStoppingMembersReadWithoutAMajorityEndsAtTheStopDeadline(t *testing.T) {
	st, conn, _ := memberWithDqliteWrites(t)
	conn.setLeader(false)
	deadline := time.Now().Add(time.Second)
	st.BoundForStop(deadline)
	err := within(t, "the read", running(func() error {
		var n int64
		return st.db.Model(&Setting{}).Count(&n).Error
	}), time.Until(deadline)+2*time.Second)
	if err == nil {
		t.Fatal("a read without a leader succeeded")
	}
}
