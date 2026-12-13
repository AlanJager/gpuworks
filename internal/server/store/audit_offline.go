package store

import (
	"context"
	"errors"
	"os"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// OpenAuditReader opens the SQLite database dsn read-only, for `gpuworks
// audit verify` beside a running server or a stopped one (ADR 0104 decision
// 10): WAL lets the read run beside the server's writes, and nothing is
// migrated or written. The Store answers the audit reads only. A replicated
// database is not opened here: it belongs to one process at a time
// (docs/adr/0107), so the command opens it as the other maintenance commands
// do.
func OpenAuditReader(dsn string) (*Store, error) {
	path, err := DatabaseFilePath(dsn)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return nil, errors.New("the audit chain is verified in a database file")
	}
	if err := refuseBesideReplica(dsn); err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	gdb, err := gorm.Open(sqlite.Open(readOnlyDSN(dsn)), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return nil, err
	}
	watchDatabase(gdb)
	s := &Store{db: gdb, readDB: gdb}
	if !gdb.Migrator().HasTable(&AuditEvent{}) {
		_ = s.Close()
		return nil, ErrNoAuditEvents
	}
	return s, nil
}

// ErrNoAuditEvents: the database predates the audit events (migration 320),
// so it holds no chain to verify.
var ErrNoAuditEvents = errors.New("this database has no audit events: it was last migrated by a release before them")

// VerifyAuditChainWith runs verify on the replicated database at path,
// opened for a maintenance read as the other maintenance commands open it
// (docs/adr/0107): only while no server holds it, and nothing is migrated
// or written. o.Release runs once the database has closed.
func VerifyAuditChainWith(ctx context.Context, path string, o OpenOptions, verify func(context.Context, *Store) error) error {
	return readMaintenanceWith(ctx, path, o, func(ctx context.Context, db *gorm.DB) error {
		if !db.Migrator().HasTable(&AuditEvent{}) {
			return ErrNoAuditEvents
		}
		return verify(ctx, &Store{db: db, readDB: db})
	})
}
