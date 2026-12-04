package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// ErrStopWriteNotMade is the error of a statement a stopping member did not
// make because the cluster did not take it before the stop's deadline
// (BoundForStop). It is joined with the statement's own error. Nothing was
// committed: what a member records when it stops is either recovered by the
// next start or superseded by the member that leads (ADR 0112, decision 9).
var ErrStopWriteNotMade = errors.New("not made: the member is stopping and the cluster did not take the statement in time")

// notMade marks err as a statement not made because the stop's deadline cut
// it, and logs it: the member records nothing else about it. Any other error,
// the caller's own cancellation included, is returned as it is.
func notMade(stop *cluster.StopDeadline, ctx context.Context, err error, statement string, log *slog.Logger) error {
	if err == nil || !stop.Passed(ctx) {
		return err
	}
	if log == nil {
		log = slog.Default()
	}
	log.Warn("a statement of the stopping member was not made: the cluster did not take it before the stop's deadline", "statement", statement, "err", err)
	return fmt.Errorf("%w: %w", ErrStopWriteNotMade, err)
}

// BoundForStop gives every statement the Store makes on its replicated pools
// the deadline: the writes in progress, and the reads and writes begun from
// now on. A statement the cluster has not taken by then fails with
// ErrStopWriteNotMade instead of waiting for a majority. A member calls it
// when a requested stop begins, before it stops its work, so the stop's own
// writes (stop markers, lease releases, session ends, final flushes) end
// within its stop budget whether or not a majority exists. A Store that is
// not replicated has no such wait and ignores it.
func (s *Store) BoundForStop(deadline time.Time) {
	if s == nil || s.writerGuard == nil {
		return
	}
	s.writerGuard.stop.Begin(deadline)
	// A call already waiting for a leader in a pool's connect, whatever its
	// context, ends at the deadline too.
	for _, db := range []*gorm.DB{s.db, s.schedulingDB} {
		if db == nil {
			continue
		}
		if pool, err := db.DB(); err == nil {
			cluster.BoundConnectsForStop(pool, deadline)
		}
	}
}

// stopBoundTxPool is what a replicated pool's transaction is: a plain, a
// read-only or a checked one.
type stopBoundTxPool interface {
	gorm.ConnPool
	Commit() error
	Rollback() error
}

// stopBoundTx is a transaction of a replicated pool. Its begin context is cut
// at a stopping member's deadline, which ends the transaction; each of its
// statements is cut there too, so a statement waiting on the cluster does not
// hold the transaction past it.
type stopBoundTx struct {
	tx      stopBoundTxPool
	ctx     context.Context
	stop    *cluster.StopDeadline
	log     *slog.Logger
	release func()
}

func (t *stopBoundTx) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	bounded := t.stop.BoundWhileStopping(ctx)
	stmt, err := t.tx.PrepareContext(bounded, query)
	return stmt, notMade(t.stop, bounded, err, statementVerb(query), t.log)
}

func (t *stopBoundTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	bounded, release := t.stop.Bound(ctx)
	defer release()
	result, err := t.tx.ExecContext(bounded, query, args...)
	return result, notMade(t.stop, bounded, err, statementVerb(query), t.log)
}

func (t *stopBoundTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	bounded := t.stop.BoundWhileStopping(ctx)
	rows, err := t.tx.QueryContext(bounded, query, args...)
	return rows, notMade(t.stop, bounded, err, statementVerb(query), t.log)
}

func (t *stopBoundTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return t.tx.QueryRowContext(t.stop.BoundWhileStopping(ctx), query, args...)
}

func (t *stopBoundTx) Commit() error {
	defer t.release()
	return notMade(t.stop, t.ctx, t.tx.Commit(), "COMMIT", t.log)
}

func (t *stopBoundTx) Rollback() error {
	defer t.release()
	return t.tx.Rollback()
}

// stopBound is the guard's deadline for a stopping member; nil without a
// guard, which bounds nothing.
func (g *writerGuard) stopBound() *cluster.StopDeadline {
	if g == nil {
		return nil
	}
	return &g.stop
}

func (g *writerGuard) logger() *slog.Logger {
	if g == nil {
		return nil
	}
	return g.log.Load()
}
