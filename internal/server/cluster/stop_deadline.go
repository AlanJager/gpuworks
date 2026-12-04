package cluster

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// ErrStopDeadline is the cause of a database call a stopping member cut at
// its stop's deadline (StopDeadline).
var ErrStopDeadline = errors.New("the member's stop deadline passed before the cluster answered")

// StopDeadline is the deadline a stopping member's database calls share.
// Before the stop it cuts nothing. Once Begin sets the deadline, a call begun
// from then on, and a call already waiting, ends at the deadline at the
// latest: without a majority the database client otherwise waits for a
// leader without limit, and a stop that waits on such a call cannot end
// (ADR 0112, decision 9). The zero value is ready to use.
type StopDeadline struct {
	once     sync.Once
	cut      context.Context
	cutNow   context.CancelCauseFunc
	stopping atomic.Bool
	begun    sync.Once
}

func (d *StopDeadline) context() context.Context {
	d.once.Do(func() { d.cut, d.cutNow = context.WithCancelCause(context.Background()) })
	return d.cut
}

// Begin sets the deadline once; a later call changes nothing.
func (d *StopDeadline) Begin(deadline time.Time) {
	if d == nil {
		return
	}
	d.context()
	d.begun.Do(func() {
		d.stopping.Store(true)
		if wait := time.Until(deadline); wait > 0 {
			time.AfterFunc(wait, func() { d.cutNow(ErrStopDeadline) })
			return
		}
		d.cutNow(ErrStopDeadline)
	})
}

// Bound is ctx cut at the deadline, for a call whose end the caller knows:
// release ends the bound once the call has returned. A call that began before
// the stop is cut too.
func (d *StopDeadline) Bound(ctx context.Context) (context.Context, func()) {
	if d == nil {
		return ctx, func() {}
	}
	bounded, cancel := context.WithCancelCause(ctx)
	cut := d.context()
	if cut.Err() != nil {
		cancel(context.Cause(cut))
		return bounded, func() {}
	}
	stop := context.AfterFunc(cut, func() { cancel(context.Cause(cut)) })
	return bounded, func() { stop(); cancel(nil) }
}

// BoundWhileStopping is ctx cut at the deadline once the stop has begun, and
// ctx itself before: for a result that outlives the call (rows), whose end
// the caller does not see. The deadline ends the bound itself.
func (d *StopDeadline) BoundWhileStopping(ctx context.Context) context.Context {
	if d == nil || !d.stopping.Load() {
		return ctx
	}
	bounded, cancel := context.WithCancelCause(ctx)
	cut := d.context()
	if cut.Err() != nil {
		// Past the deadline: cut now, not on the goroutine AfterFunc starts.
		cancel(context.Cause(cut))
		return bounded
	}
	context.AfterFunc(cut, func() { cancel(context.Cause(cut)) })
	return bounded
}

// Passed reports whether ctx, made by Bound or BoundWhileStopping, ended at
// the deadline rather than by its caller.
func (d *StopDeadline) Passed(ctx context.Context) bool {
	return d != nil && errors.Is(context.Cause(ctx), ErrStopDeadline)
}

// BoundConnectsForStop gives a native pool's connection attempts the
// deadline: from then on, and for the ones already waiting, finding a leader
// ends at the deadline whatever context the caller gave. That wait is where a
// call without a majority stays, and a read begun before the stop would
// otherwise never return. A pool that is not native has no such wait and is
// left as it is.
func BoundConnectsForStop(pool *sql.DB, deadline time.Time) {
	if pool == nil {
		return
	}
	if owner, ok := pool.Driver().(interface{ stopDeadline() *StopDeadline }); ok {
		owner.stopDeadline().Begin(deadline)
	}
}
