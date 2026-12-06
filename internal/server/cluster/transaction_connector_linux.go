//go:build linux && dqlite

package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"
)

// openTransactionSQL wraps a native connector so failed transaction
// completion discards its wire. Only the ordinary pool queues writers.
func openTransactionSQL(connector driver.Connector, admission bool) *sql.DB {
	owner := &transactionSQLConnector{Connector: connector}
	if admission {
		owner.writer = make(chan struct{}, 1)
	}
	return sql.OpenDB(owner)
}

// notSent marks err as a wait for a leader the stop gave up.
func notSent(err error) error {
	return fmt.Errorf("%w: %w", ErrStopNotSent, err)
}

// errWriterQueue is what a write cut in the writer admission queue was
// waiting for.
var errWriterQueue = errors.New("waiting for the database writer")

type transactionSQLConnector struct {
	driver.Connector
	writer chan struct{}
	// stop bounds the waits for a leader once the member stops: the leader
	// search in Connect and the writer admission queue (BoundConnectsForStop).
	stop StopDeadline
}

func (c *transactionSQLConnector) stopDeadline() *StopDeadline { return &c.stop }

// Returning this per-pool owner preserves admission across independent Store
// bindings without a global pool registry or a separate Store lifetime.
func (c *transactionSQLConnector) Driver() driver.Driver { return c }

func (c *transactionSQLConnector) Open(name string) (driver.Conn, error) {
	// database/sql opens through Connect; Open has no context to bound.
	return wrapTransactionSQLConn(c.Connector.Driver().Open(name))
}

func (c *transactionSQLConnector) acquireWriter(ctx context.Context) (func(), error) {
	if c.writer != nil {
		if observed := observeTransactionBegin(ctx, "admission_queue"); observed != nil {
			defer observed()
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.writer == nil {
		// The local-only scheduling connector deliberately has no admission.
		return func() {}, nil
	}
	// The queue is a wait for a leader too when the writer ahead is the one
	// waiting for it. The stop cuts it only once a leader search found no
	// leader, and its cut concludes nothing: the writer ahead may be slow on
	// a leader that is there.
	queued, done, cut := c.stop.boundLeaderWait(ctx, false)
	select {
	case c.writer <- struct{}{}:
		// A free writer is taken before anything else: a select between it
		// and a wait the stop already ended would pick either.
		done()
	default:
		select {
		case c.writer <- struct{}{}:
			done()
		case <-queued.Done():
			done()
			if cut() {
				return nil, notSent(errWriterQueue)
			}
			return nil, ctx.Err()
		}
	}
	var once sync.Once
	release := func() { once.Do(func() { <-c.writer }) }
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// Connect searches for the leader; once the member stops, the search is
// given up as StopDeadline says and fails with ErrStopNotSent. A connection
// it returns is never cut by the stop.
func (c *transactionSQLConnector) Connect(ctx context.Context) (driver.Conn, error) {
	search, done, cut := c.stop.boundLeaderWait(ctx, true)
	conn, err := c.Connector.Connect(search)
	ended := search.Err() != nil
	done()
	if err != nil && cut() {
		return nil, notSent(err)
	}
	if !ended {
		// The search ended on an answer (a connection, or an error of the
		// leader's own), not on its context: there is a leader, whatever an
		// earlier search concluded.
		c.stop.leaderless.Store(false)
	}
	return wrapTransactionSQLConn(conn, err)
}

func wrapTransactionSQLConn(conn driver.Conn, err error) (driver.Conn, error) {
	if err != nil {
		return nil, err
	}
	native, ok := conn.(*dqlitedriver.Conn)
	if !ok {
		return nil, errors.Join(errors.New("transaction SQL requires a native dqlite connection"), conn.Close())
	}
	return &transactionSQLConn{checkpointConn: checkpointConn{native}}, nil
}

// Embedding the concrete SDK connection preserves its optional execution,
// preparation, and row interfaces. Transaction completion is wrapped, and
// every statement, BEGIN and COMMIT included, is sent past a checkpoint
// (checkpointConn).
type transactionSQLConn struct {
	checkpointConn
	invalid atomic.Bool
}

func (c *transactionSQLConn) IsValid() bool { return !c.invalid.Load() }

// database/sql serializes driver calls on this connection. Failed completion
// discards its wire before writer admission is released; the later pool close
// must not close the same SDK connection again.
func (c *transactionSQLConn) Close() error {
	if !c.invalid.CompareAndSwap(false, true) {
		return nil
	}
	return c.Conn.Close()
}

func (c *transactionSQLConn) Begin() (driver.Tx, error) {
	if !c.IsValid() {
		return nil, driver.ErrBadConn
	}
	var tx driver.Tx
	err := sendPastCheckpoint(context.Background(), "BEGIN", func() (err error) {
		tx, err = c.Conn.Begin()
		return err
	})
	if err != nil {
		return nil, err
	}
	return &transactionSQLTx{Tx: tx, conn: c}, nil
}

func (c *transactionSQLConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	if !c.IsValid() {
		return nil, driver.ErrBadConn
	}
	release, _ := ctx.Value(writerAdmissionKey{}).(func())
	observed := observeTransactionBegin(ctx, "driver_begin")
	var tx driver.Tx
	var err error
	if release != nil && !options.ReadOnly {
		tx, err = c.beginOwningWriter(ctx)
	} else {
		err = sendPastCheckpoint(ctx, "BEGIN", func() (err error) {
			tx, err = c.Conn.BeginTx(ctx, options)
			return err
		})
	}
	if observed != nil {
		observed()
	}
	if err != nil {
		return nil, err
	}
	return &transactionSQLTx{Tx: tx, conn: c, releaseWriter: release, ctx: ctx}, nil
}

// beginOwningWriter starts an admitted transaction that holds the database
// write lock from its first statement. A deferred transaction takes a read
// snapshot on its first SELECT; if a writer outside this admission (the
// local scheduling pool, or a statement run outside a transaction) commits
// before the transaction's first write, that write fails at once with a
// snapshot conflict that no busy timeout can wait out. Owning the writer up
// front makes the other writer wait instead.
func (c *transactionSQLConn) beginOwningWriter(ctx context.Context) (driver.Tx, error) {
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE", nil); err != nil {
		return nil, err
	}
	return ownedWriterTx{conn: c.Conn}, nil
}

// ownedWriterTx completes a transaction begun by beginOwningWriter when its
// owner has no lifetime context, as the SDK transaction does.
type ownedWriterTx struct{ conn *dqlitedriver.Conn }

func (tx ownedWriterTx) Commit() error {
	_, err := tx.conn.ExecContext(context.Background(), "COMMIT", nil)
	return err
}

func (tx ownedWriterTx) Rollback() error {
	_, err := tx.conn.ExecContext(context.Background(), "ROLLBACK", nil)
	return err
}

type transactionSQLTx struct {
	driver.Tx
	conn          *transactionSQLConn
	releaseWriter func()
	ctx           context.Context
}

func (tx *transactionSQLTx) Commit() error {
	return tx.complete("COMMIT", tx.Tx.Commit)
}

func (tx *transactionSQLTx) Rollback() error {
	return tx.complete("ROLLBACK", tx.Tx.Rollback)
}

func (tx *transactionSQLTx) complete(statement string, legacy func() error) error {
	if tx.releaseWriter != nil {
		defer tx.releaseWriter()
	}
	var err error
	if tx.ctx == nil {
		// Begin has no lifetime context; retain the SDK compatibility path.
		err = sendPastCheckpoint(context.Background(), statement, legacy)
	} else if err = tx.ctx.Err(); err == nil {
		// The pinned SDK Tx methods replace the BeginTx context with
		// Background. Send their same single statement through the native
		// connection so its original deadline bounds the response read.
		// The patched go-dqlite client that a build with the cluster runtime
		// links also ends an in-flight call on cancellation and never reports
		// a canceled or timed-out call as driver.ErrBadConn, which would
		// replay it (ADR 0080, decision 6).
		// A refusal for a checkpoint comes before the statement runs, so
		// it is sent again on this connection (sendPastCheckpoint); the
		// transaction is still open as it was.
		_, err = tx.conn.ExecContext(tx.ctx, statement, nil)
	}
	if err != nil {
		// A failed or canceled completion may leave the native transaction
		// open. Discard its wire before releasing admission; never replay SQL.
		if closeErr := tx.conn.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}
	return err
}

var (
	_ driver.Validator          = (*transactionSQLConn)(nil)
	_ driver.ConnBeginTx        = (*transactionSQLConn)(nil)
	_ driver.ConnPrepareContext = (*transactionSQLConn)(nil)
	_ driver.ExecerContext      = (*transactionSQLConn)(nil)
	_ driver.QueryerContext     = (*transactionSQLConn)(nil)
	_ driver.Execer             = (*transactionSQLConn)(nil)
	_ driver.Queryer            = (*transactionSQLConn)(nil)
)
