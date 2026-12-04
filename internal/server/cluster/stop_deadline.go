package cluster

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// ErrStopNotSent is the error of a database call a stopping member gave up
// while it was still waiting for a leader: in the native pool's leader search
// or in its writer admission queue. The call never reached a leader, so it
// made nothing (ADR 0112, decision 9). It is joined with the client's own
// error.
var ErrStopNotSent = errors.New("not sent: the member is stopping and found no database leader before its stop deadline")

// errStopCut is the cause a wait for a leader is cut with.
var errStopCut = errors.New("stop deadline")

// StopDeadline bounds the waits for a database leader of a stopping member,
// and only those: a statement already on a connection to a leader is never
// cut, so with a majority every write the stop makes is made however late
// it comes. Before Begin nothing is cut. After it, a wait for a leader ends
// once it is past the deadline and has also waited leaderSearchGrace, the
// longest a follower waits before it campaigns: a wait that spans a leader
// election (a stopping leader hands its leadership over) still finds the new
// leader. Only a leader search cut that way shows the cluster has no leader
// for this stop; after it, a leader search still asks for the leader for the
// shortest election timer before it gives up, and finding one clears the
// mark. A wait in the writer admission queue is cut only while that mark is
// set, with the same timing: without it, the writer ahead is on a leader
// (slow storage, say) or in a leader search the stop bounds, and a queue
// wait cut then would drop a write the cluster could make. The zero value is
// ready to use.
type StopDeadline struct {
	mu       sync.Mutex
	deadline time.Time
	begun    bool
	// grace is the leader search a wait gets after the deadline; zero is
	// leaderSearchGrace. retry is the search a leader search still gets once
	// the stop found no leader; zero is leaderRetry.
	grace, retry time.Duration
	// leaderless is set when a leader search was cut: no leader was found
	// for an election window past the deadline. A queue wait never sets it.
	leaderless atomic.Bool
}

// leaderRetry is how long a leader search still asks once the stop has
// found no leader: the shortest a follower waits before it campaigns, enough
// for one attempt to reach a leader that is there.
func leaderRetry() time.Duration {
	shortest, _ := ProcessStorageTier().ElectionTimer()
	return shortest
}

// leaderSearchGrace is how long a wait for a leader must have lasted before
// a stop gives it up: the longest a follower of this process's tier waits
// before it campaigns.
func leaderSearchGrace() time.Duration {
	_, longest := ProcessStorageTier().ElectionTimer()
	return longest
}

// Begin sets the deadline once; a later call changes nothing.
func (d *StopDeadline) Begin(deadline time.Time) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.begun {
		d.begun, d.deadline = true, deadline
	}
}

// Begun reports whether the stop has begun.
func (d *StopDeadline) Begun() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.begun
}

// cutAt is when a wait for a leader that began at start is given up, and
// whether the stop has begun at all. It is polled, so a wait that began
// before the stop is cut too.
func (d *StopDeadline) cutAt(start time.Time, search bool) (time.Time, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.begun {
		return time.Time{}, false
	}
	if !search && !d.leaderless.Load() {
		// A queue wait is cut only once a leader search has shown there is
		// no leader: until then the writer ahead is on a leader, slow or
		// not, or in a leader search the stop bounds, so the queue ends
		// with it.
		return time.Time{}, false
	}
	if d.leaderless.Load() {
		retry := d.retry
		if retry <= 0 {
			retry = leaderRetry()
		}
		return later(d.deadline, start.Add(retry)), true
	}
	grace := d.grace
	if grace <= 0 {
		grace = leaderSearchGrace()
	}
	return later(d.deadline, start.Add(grace)), true
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// stopPoll is how often a wait for a leader checks whether the stop has
// reached it.
const stopPoll = 50 * time.Millisecond

// boundLeaderWait is ctx for one wait for a leader, ended when the stop
// gives the wait up; release ends it once the wait is over. cut reports
// whether the stop ended it. search is a leader search, whose cut records
// that the cluster had no leader; a queue wait's cut records nothing.
func (d *StopDeadline) boundLeaderWait(ctx context.Context, search bool) (bounded context.Context, release func(), cut func() bool) {
	if d == nil {
		return ctx, func() {}, func() bool { return false }
	}
	start := time.Now()
	bounded, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	check := func() bool {
		at, begun := d.cutAt(start, search)
		if begun && !time.Now().Before(at) {
			if search {
				d.leaderless.Store(true)
			}
			cancel(errStopCut)
			return true
		}
		return false
	}
	if !check() {
		go func() {
			ticker := time.NewTicker(stopPoll)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-bounded.Done():
					return
				case <-ticker.C:
					if check() {
						return
					}
				}
			}
		}()
	}
	var once sync.Once
	return bounded, func() { once.Do(func() { close(done); cancel(nil) }) }, func() bool {
		return errors.Is(context.Cause(bounded), errStopCut)
	}
}

// BoundConnectsForStop begins the stop for a native pool's waits for a
// leader (StopDeadline): its leader searches and its writer admission
// queue, the ones already waiting included, whatever context their caller
// gave. A pool that is not native has no such wait and is left as it is.
func BoundConnectsForStop(pool *sql.DB, deadline time.Time) {
	if pool == nil {
		return
	}
	if owner, ok := pool.Driver().(interface{ stopDeadline() *StopDeadline }); ok {
		owner.stopDeadline().Begin(deadline)
	}
}
