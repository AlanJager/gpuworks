package store

import (
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// ErrUnknownNamespace is returned for a namespace the Store was not opened
// with: its tables may not exist, so no handle is handed out for them.
var ErrUnknownNamespace = errors.New("no migration set with this namespace was opened with the store")

// ExtensionTables is how an extension reaches its own tables, the ones its
// MigrationSet created; like CloudLedger, it is the named door to them, and
// the raw handle DB() returns stays for tests.
//
// The contract, which callers keep and the handle does not police: read and
// write only tables whose names start with TablePrefix; reach core data only
// through Store's methods. Write runs on the single writer connection, so a
// function given to Write must not call the Store, Read or another Write (it
// would wait on the connection it holds), and nothing is published on the
// bus for these tables.
type ExtensionTables struct {
	set    MigrationSet
	writer *gorm.DB
	reader *gorm.DB
	// store and owner are set on a module's handle (ExtensionTablesOf), for
	// its audited writes.
	store *Store
	owner string
}

// ExtensionTables is the handle to the tables of namespace, which must be
// one of the sets the Store was opened with (OpenOptions.Extensions).
func (s *Store) ExtensionTables(namespace string) (*ExtensionTables, error) {
	for _, set := range s.extensions {
		if set.Namespace == namespace {
			return &ExtensionTables{set: set, writer: s.db, reader: s.reader()}, nil
		}
	}
	return nil, fmt.Errorf("%w: %q", ErrUnknownNamespace, namespace)
}

// Namespace is the set the handle belongs to.
func (t *ExtensionTables) Namespace() string { return t.set.Namespace }

// TablePrefix starts the name of every table the handle may use.
func (t *ExtensionTables) TablePrefix() string { return t.set.TablePrefix }

// Write runs fn in one transaction on the writer: it commits when fn returns
// nil and rolls back otherwise.
func (t *ExtensionTables) Write(fn func(tx *gorm.DB) error) error {
	return t.writer.Transaction(fn)
}

// Read runs fn in one read transaction on the read pool, so its queries see
// one snapshot and never wait on a write in flight. An in-memory database
// has no read pool and reads on the writer.
func (t *ExtensionTables) Read(fn func(db *gorm.DB) error) error {
	return t.reader.Transaction(fn)
}

// ownedBy is t for the module owner: its audited writes may name only the
// owner's actions (WriteAudited).
func (t *ExtensionTables) ownedBy(s *Store, owner string) *ExtensionTables {
	out := *t
	out.store, out.owner = s, owner
	return &out
}

// ExtensionTablesOf is the handle to the tables of namespace for the module
// owner, whose audited writes name only owner's actions.
func (s *Store) ExtensionTablesOf(namespace, owner string) (*ExtensionTables, error) {
	t, err := s.ExtensionTables(namespace)
	if err != nil {
		return nil, err
	}
	return t.ownedBy(s, owner), nil
}

// WriteAudited is Write with a's event on obj appended in the same
// transaction (ADR 0104 decision 5): the module's write and its event commit
// or roll back together. a comes from the module's Host (Host.Audit), and
// its action must be the module's own, <owner>.<verb>; any other is refused
// with AUDIT_ACTION_NOT_OWNED before anything is written.
func (t *ExtensionTables) WriteAudited(a Audit, obj AuditObject, fn func(tx *gorm.DB) error) error {
	if t.store == nil || t.owner == "" {
		return errors.New("extension tables: this handle has no owner to record audit events for")
	}
	if !strings.HasPrefix(a.Action, t.owner+".") || len(a.Action) == len(t.owner)+1 {
		return messages.AuditActionNotOwned(t.owner, a.Action)
	}
	// The event is the caller's tenant's, whatever the object (decision 5:
	// an extension writes only in its caller's tenant); the module's own
	// tables store no tenant the event could take instead.
	obj.Tenant = a.Tenant
	if obj.Tenant == 0 {
		obj.Tenant = DefaultTenantID
	}
	return t.store.settleAudit(a, t.writer.Transaction(func(tx *gorm.DB) error {
		if err := fn(tx); err != nil {
			return err
		}
		return t.store.recordAudit(tx, a, obj)
	}))
}
