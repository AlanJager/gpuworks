package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// errNoAvailableLeader is go-dqlite's protocol.ErrNoAvailableLeader text: what
// its connector returns once its context ends without a connection.
var errNoAvailableLeader = errors.New("no available dqlite leader server found")

// localOnlyDqliteConnector behaves as a cluster member's local-only scheduling
// pool does under go-dqlite (cluster/database_process_linux.go): while this
// member's database node is a follower, every connect attempt finds the leader
// elsewhere and the local-only dial refuses it. go-dqlite retries without a
// limit, backing off from 100 ms doubling to 1 s with a sleep that its context
// does not interrupt, and checks the context only between attempts. While the
// node leads, a connect opens the database at once.
type localOnlyDqliteConnector struct {
	dsn  string
	drv  driver.Driver
	stop chan struct{} // the process ends: the only exit besides the context

	mu        sync.Mutex
	leader    bool
	connects  int
	deadlines []time.Duration // time left on each Connect's context; -1 without a deadline
}

func (c *localOnlyDqliteConnector) setLeader(leader bool) {
	c.mu.Lock()
	c.leader = leader
	c.mu.Unlock()
}

func (c *localOnlyDqliteConnector) seen() (int, []time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connects, append([]time.Duration(nil), c.deadlines...)
}

func (c *localOnlyDqliteConnector) forget() {
	c.mu.Lock()
	c.connects, c.deadlines = 0, nil
	c.mu.Unlock()
}

func (c *localOnlyDqliteConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c.mu.Lock()
	c.connects++
	left := time.Duration(-1)
	if deadline, ok := ctx.Deadline(); ok {
		left = time.Until(deadline)
	}
	c.deadlines = append(c.deadlines, left)
	c.mu.Unlock()
	backoff := 100 * time.Millisecond
	for {
		c.mu.Lock()
		leader := c.leader
		c.mu.Unlock()
		if leader {
			return c.drv.Open(c.dsn)
		}
		// The leader is another member's node, which the local-only dial refuses.
		select {
		case <-ctx.Done():
			return nil, errNoAvailableLeader
		case <-c.stop:
			return nil, errNoAvailableLeader
		default:
		}
		time.Sleep(backoff)
		if backoff *= 2; backoff > time.Second {
			backoff = time.Second
		}
	}
}

func (c *localOnlyDqliteConnector) Driver() driver.Driver { return c.drv }

// schedulingRole is the role source the native runtime installs: where the
// database leader is, as this member last observed it.
type schedulingRole struct {
	mu    sync.Mutex
	local bool
	err   error
}

func (r *schedulingRole) set(local bool, err error) {
	r.mu.Lock()
	r.local, r.err = local, err
	r.mu.Unlock()
}

func (r *schedulingRole) observe(context.Context) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.local, r.err
}

// memberWithLocalOnlyScheduling is a replicated Store whose scheduling pool is
// the local-only go-dqlite pool above, leading, with this member's scheduling
// leadership begun: a cluster member's store just after it took the controller.
func memberWithLocalOnlyScheduling(t *testing.T) (*Store, *localOnlyDqliteConnector, *schedulingRole) {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "member.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	normal, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	normal.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = normal.Close() })
	conn := &localOnlyDqliteConnector{dsn: dsn, drv: normal.Driver(), stop: make(chan struct{}), leader: true}
	scheduling := sql.OpenDB(conn)
	// One connection, as the cluster opens it; none kept idle, so every
	// transaction connects as a member's does once its node stops leading.
	scheduling.SetMaxOpenConns(1)
	scheduling.SetMaxIdleConns(0)
	t.Cleanup(func() {
		close(conn.stop)
		_ = scheduling.Close()
	})
	st, err := OpenReplicated(t.Context(), normal, scheduling, bus.New(), RuntimeBackend{})
	if err != nil {
		t.Fatal(err)
	}
	for _, ddl := range []string{
		"CREATE TABLE cluster_identities (id INTEGER PRIMARY KEY)",
		"CREATE TABLE cluster_admissions (key_fingerprint TEXT PRIMARY KEY, revoked_at DATETIME)",
	} {
		if err := st.db.Exec(ddl).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := st.db.AutoMigrate(&Setting{}); err != nil {
		t.Fatal(err)
	}
	role := &schedulingRole{local: true}
	st.SetLocalSchedulingLeader(role.observe)
	if err := st.BeginSchedulingLeadership(t.Context()); err != nil {
		t.Fatalf("begin scheduling leadership as the leader: %v", err)
	}
	return st, conn, role
}

// noteLossWithin runs the controller's leadership-loss callback and returns its
// error, failing the test when it has not returned within bound.
func noteLossWithin(t *testing.T, st *Store, bound time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- st.NoteSchedulingLeadership(context.Background(), false) }()
	select {
	case err := <-done:
		return err
	case <-time.After(bound):
		t.Fatalf("recording the leadership loss did not return within %s", bound)
		return nil
	}
}

func generation(t *testing.T, st *Store) uint64 {
	t.Helper()
	g, err := st.SchedulingGeneration(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// A member that lost scheduling leadership to another member records the loss
// at once, without connecting: its local-only pool cannot reach the database
// until it leads again, and the new leader's acquisition advances the
// generation. Before this was bounded, the loss write waited on the connection
// until this member led again (19 s to 47 min in the soak, each one a stall
// report). The member stays fenced, and when it leads again the generation
// advances exactly once.
func TestSchedulingLeadershipLossToAnotherMemberDoesNotWaitForTheDatabase(t *testing.T) {
	st, conn, role := memberWithLocalOnlyScheduling(t)
	before := generation(t, st)

	conn.setLeader(false)
	role.set(false, nil)
	conn.forget()
	if err := noteLossWithin(t, st, time.Second); err != nil {
		t.Fatalf("record the loss: %v", err)
	}
	if connects, _ := conn.seen(); connects != 0 {
		t.Fatalf("recording a loss to another member connected %d time(s) through the local-only pool", connects)
	}
	if err := st.RejectStaleSchedulingGeneration(t.Context()); !errors.Is(err, ErrStaleSchedulingGeneration) {
		t.Fatalf("after the loss the member may still schedule: %v", err)
	}
	if err := st.WithSchedulingTx(t.Context(), func(*SchedulingTx) error { return nil }); !errors.Is(err, ErrStaleSchedulingGeneration) {
		t.Fatalf("a placement after the loss = %v, want it refused", err)
	}

	// The member leads again.
	conn.setLeader(true)
	role.set(true, nil)
	if err := st.BeginSchedulingLeadership(t.Context()); err != nil {
		t.Fatalf("begin scheduling leadership again: %v", err)
	}
	if got := generation(t, st); got != before+1 {
		t.Fatalf("generation after leading again = %d, want %d (one advance for the new term)", got, before+1)
	}
	if err := st.WithSchedulingTx(t.Context(), func(*SchedulingTx) error { return nil }); err != nil {
		t.Fatalf("a placement in the new term: %v", err)
	}
}

// When the member cannot tell where the leader is, it may still lead, so the
// loss still tries to advance the generation, but within the scheduling
// transaction bound: the connection attempt carries a deadline, and the call
// returns the connector's error instead of waiting. The member stays fenced.
func TestSchedulingLeadershipLossWithAnUnknownRoleIsBounded(t *testing.T) {
	st, conn, role := memberWithLocalOnlyScheduling(t)

	conn.setLeader(false)
	role.set(false, errors.New("leader observation timed out"))
	conn.forget()
	start := time.Now()
	err := noteLossWithin(t, st, schedulingTransactionTimeout+2*time.Second)
	if err == nil {
		t.Fatal("a loss whose advance could not reach the database reported success")
	}
	connects, deadlines := conn.seen()
	if connects == 0 {
		t.Fatal("with the role unknown the loss did not try to advance the generation")
	}
	for _, left := range deadlines {
		if left < 0 || left > schedulingTransactionTimeout {
			t.Fatalf("the advance connected with %v left on its context, want a deadline within %s", left, schedulingTransactionTimeout)
		}
	}
	if took := time.Since(start); took < schedulingTransactionTimeout-time.Second {
		t.Fatalf("the bounded advance gave up after %s, before its %s bound", took, schedulingTransactionTimeout)
	}
	if err := st.RejectStaleSchedulingGeneration(t.Context()); !errors.Is(err, ErrStaleSchedulingGeneration) {
		t.Fatalf("after the loss the member may still schedule: %v", err)
	}
}

// When the role cannot be observed but this member's node in fact still leads,
// the loss advances the generation, as before: the barrier is kept whenever
// the advance can be made.
func TestSchedulingLeadershipLossWithAnUnknownRoleStillAdvancesWhenItCan(t *testing.T) {
	st, conn, role := memberWithLocalOnlyScheduling(t)
	before := generation(t, st)

	role.set(false, errors.New("leader observation timed out"))
	conn.forget()
	if err := noteLossWithin(t, st, time.Second); err != nil {
		t.Fatalf("record the loss: %v", err)
	}
	if connects, _ := conn.seen(); connects == 0 {
		t.Fatal("the loss did not write the advance")
	}
	if got := generation(t, st); got != before+1 {
		t.Fatalf("generation after the loss = %d, want %d", got, before+1)
	}
}
