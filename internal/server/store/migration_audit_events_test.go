package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/extpkg/compat"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
	"gpuworks.ai/gpuworks/internal/version"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// auditDatabaseBeforeAudit is a file database migrated through every
// migration before audit_events, the shape a release before audit events
// leaves, open.
func auditDatabaseBeforeAudit(t *testing.T) *gorm.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeGorm(t, db) })
	var through []migration
	for _, m := range migrations {
		if m.Version < migrationByName(t, "audit_events").Version {
			through = append(through, m)
		}
	}
	if err := migrateDB(db, through); err != nil {
		t.Fatalf("migrating to before audit_events: %v", err)
	}
	return db
}

func auditMarkers(t *testing.T, db *gorm.DB) []PluginMarker {
	t.Helper()
	var rows []PluginMarker
	if err := db.Where("name = ?", AuditMarker).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// auditSchema is the DDL of audit_events and its indexes, by name.
func auditSchema(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []struct{ Name, SQL string }
	if err := db.Raw(`SELECT name, sql FROM sqlite_master WHERE tbl_name = 'audit_events' AND sql IS NOT NULL`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r.Name] = r.SQL
	}
	return out
}

// assertAuditSchema checks the table and its seven indexes (ADR 0104
// decisions 1 and 8).
func assertAuditSchema(t *testing.T, schema map[string]string) {
	t.Helper()
	if schema["audit_events"] != auditEventsDDL {
		t.Fatalf("audit_events is\n  %s\nwant\n  %s", schema["audit_events"], auditEventsDDL)
	}
	if len(schema) != 1+len(auditEventsIndexes) {
		t.Fatalf("audit_events has %d schema objects, want the table and %d indexes: %v", len(schema), len(auditEventsIndexes), schema)
	}
	for _, ix := range auditEventsIndexes {
		want := "CREATE INDEX `" + ix.name + "` ON `audit_events`(" + ix.columns + ")"
		if schema[ix.name] != want {
			t.Fatalf("index %s is %q, want %q", ix.name, schema[ix.name], want)
		}
	}
}

// The migration creates audit_events with its indexes and the audit marker
// written by this build; running it again changes nothing and leaves one
// marker.
func TestAuditEventsMigrationCreatesTheTableAndItsMarker(t *testing.T) {
	db := auditDatabaseBeforeAudit(t)
	m := migrationByName(t, "audit_events")
	if m.Version != 320 || LatestMigration() < m.Version {
		t.Fatalf("audit_events is migration %d, want 320 at or before the head (%d)", m.Version, LatestMigration())
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	assertAuditSchema(t, auditSchema(t, db))
	if got := auditMarkers(t, db); len(got) != 1 || got[0].Version != AuditMarkerVersion || got[0].WrittenBy != version.Version || got[0].UpdatedAt.IsZero() {
		t.Fatalf("audit marker = %+v, want version 1 written by %s", got, version.Version)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	var records int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&records).Error; err != nil || records != 1 {
		t.Fatalf("migration records=%d err=%v", records, err)
	}
	if got := auditMarkers(t, db); len(got) != 1 {
		t.Fatalf("audit markers after a second run = %+v, want one", got)
	}
}

// Applying the step itself twice, as a second process racing the first start
// would, finds the table and the marker in place and changes nothing.
func TestAuditEventsMigrationStepIsIdempotent(t *testing.T) {
	db := auditDatabaseBeforeAudit(t)
	for i := 0; i < 2; i++ {
		if err := db.Transaction(addAuditEvents); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}
	assertAuditSchema(t, auditSchema(t, db))
	if got := auditMarkers(t, db); len(got) != 1 || got[0].Version != 1 {
		t.Fatalf("audit markers after two runs = %+v", got)
	}
}

// The step never lowers an audit marker a later release raised.
func TestAuditEventsMigrationKeepsAHigherMarker(t *testing.T) {
	db := auditDatabaseBeforeAudit(t)
	if err := db.Create(&PluginMarker{Name: AuditMarker, Version: 2, WrittenBy: "v27.6.0", UpdatedAt: time.Now().UTC()}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(addAuditEvents); err != nil {
		t.Fatal(err)
	}
	if got := auditMarkers(t, db); len(got) != 1 || got[0].Version != 2 || got[0].WrittenBy != "v27.6.0" {
		t.Fatalf("audit marker = %+v, want version 2 by v27.6.0 kept", got)
	}
}

// A failure after the table was created rolls back the table, its indexes,
// the migration record and the marker together.
func TestAuditEventsMigrationRollsBackItsStepRecordAndMarker(t *testing.T) {
	db := auditDatabaseBeforeAudit(t)
	m := migrationByName(t, "audit_events")
	failing := m
	failing.Apply = func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		if !tx.Migrator().HasTable("audit_events") || len(auditMarkers(t, tx)) != 1 {
			return fmt.Errorf("the step did not run before the injected failure")
		}
		return fmt.Errorf("injected failure after the schema change")
	}
	if err := migrateDB(db, []migration{failing}); err == nil {
		t.Fatal("the injected failure did not fail the migration")
	}
	if got := auditSchema(t, db); len(got) != 0 {
		t.Fatalf("audit_events survived the rollback: %v", got)
	}
	var records int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&records).Error; err != nil || records != 0 {
		t.Fatalf("migration records=%d err=%v, want 0", records, err)
	}
	if got := auditMarkers(t, db); len(got) != 0 {
		t.Fatalf("audit marker survived the rollback: %+v", got)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("the retried migration failed: %v", err)
	}
	assertAuditSchema(t, auditSchema(t, db))
}

// The table refuses rows that break its rules: no tenant, an unknown actor
// kind or result, a refusal without a code, a short hash, an anchor hash
// outside audit.trim, an oversize text.
func TestAuditEventsTableConstraints(t *testing.T) {
	db := auditDatabaseBeforeAudit(t)
	if err := migrateDB(db, []migration{migrationByName(t, "audit_events")}); err != nil {
		t.Fatal(err)
	}
	h := strings.Repeat("a", 32)
	insert := func(id int, tenant int, kind, action, result string, code any, hash string, anchor any, name string) error {
		return db.Exec(`INSERT INTO audit_events (id, at, tenant_id, actor_kind, actor_name, action, result, code, hash_version, prev_hash, hash, anchor_hash)
			VALUES (?, 1, ?, ?, ?, ?, ?, ?, 1, CAST(? AS BLOB), CAST(? AS BLOB), ?)`, id, tenant, kind, name, action, result, code, h, hash, anchor).Error
	}
	if err := insert(1, 1, "session", "nodes.delete", "ok", nil, h, nil, "alice"); err != nil {
		t.Fatalf("a valid row: %v", err)
	}
	for name, err := range map[string]error{
		"no tenant":            insert(2, 0, "session", "nodes.delete", "ok", nil, h, nil, "alice"),
		"unknown actor kind":   insert(3, 1, "robot", "nodes.delete", "ok", nil, h, nil, "alice"),
		"unknown result":       insert(4, 1, "session", "nodes.delete", "maybe", nil, h, nil, "alice"),
		"refused without code": insert(5, 1, "session", "nodes.delete", "refused", nil, h, nil, "alice"),
		"ok with a code":       insert(6, 1, "session", "nodes.delete", "ok", "X", h, nil, "alice"),
		"short hash":           insert(7, 1, "session", "nodes.delete", "ok", nil, "abc", nil, "alice"),
		"anchor outside trim":  insert(8, 1, "session", "nodes.delete", "ok", nil, h, []byte(h), "alice"),
		"trim without anchor":  insert(9, 1, "system", "audit.trim", "ok", nil, h, nil, "retention"),
		"name too long":        insert(10, 1, "session", "nodes.delete", "ok", nil, h, nil, strings.Repeat("x", 65)),
	} {
		if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
			t.Errorf("%s: err = %v, want a CHECK failure", name, err)
		}
	}
}

// The marker the store writes is the one this build reads, at the same
// version; one at the next version, or a build that does not know the
// marker, refuses to start (ADR 0104 decision 1).
func TestTheAuditMarkerIsOneThisBuildReads(t *testing.T) {
	if got, ok := compat.CoreMarkers()[AuditMarker]; !ok || got != AuditMarkerVersion {
		t.Fatalf("compat reads %s at %d (listed %v), the store writes %d", AuditMarker, got, ok, AuditMarkerVersion)
	}
	if AuditHashVersion != AuditMarkerVersion {
		t.Fatalf("encoding version %d is not the marker version %d: a new encoding raises the marker", AuditHashVersion, AuditMarkerVersion)
	}
	stored := []extapi.Marker{{Name: AuditMarker, Version: AuditMarkerVersion, WrittenBy: "v26.12.1"}}
	if err := compat.CheckStartup(stored); err != nil {
		t.Fatalf("this build refuses its own audit marker: %v", err)
	}
	newer := []extapi.Marker{{Name: AuditMarker, Version: AuditMarkerVersion + 1, WrittenBy: "v27.6.0"}}
	if err := compat.CheckStartup(newer); extapi.CodeOf(err) != extapi.ErrorStateTooNew {
		t.Fatalf("audit marker at the next version = %v, want %s", err, extapi.ErrorStateTooNew)
	}
	known := compat.CoreMarkers()
	delete(known, AuditMarker)
	if err := extapi.CheckMarkers(stored, known); extapi.CodeOf(err) != extapi.ErrorStateTooNew {
		t.Fatalf("a build that does not know the audit marker = %v, want %s", err, extapi.ErrorStateTooNew)
	}
}

// A database upgraded from the migration before audit_events and a new one
// have the same audit_events.
func TestUpgradedAndNewDatabasesHaveTheSameAuditTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	var through []migration
	for _, m := range migrations {
		if m.Version < migrationByName(t, "audit_events").Version {
			through = append(through, m)
		}
	}
	if err := migrateDB(db, through); err != nil {
		t.Fatal(err)
	}
	closeGorm(t, db)
	upgraded, err := Open(path, bus.New())
	if err != nil {
		t.Fatalf("upgrading a database from before audit_events: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	fresh, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	got, want := auditSchema(t, upgraded.DB()), auditSchema(t, fresh.DB())
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("upgraded\n  %v\nnew\n  %v", got, want)
	}
	assertAuditSchema(t, want)
}
