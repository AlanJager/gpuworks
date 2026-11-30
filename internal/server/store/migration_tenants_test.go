package store

import (
	"fmt"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// tenantsDB is a database in the shape before migration 254: users and
// user_identities without tenant_id, with the global unique keys, holding two
// accounts and one link.
func tenantsDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&SchemaMigration{}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT, password_hash TEXT, role TEXT, local_admin BOOLEAN NOT NULL DEFAULT 0, disabled_at DATETIME, created_at DATETIME, updated_at DATETIME)`,
		`CREATE UNIQUE INDEX idx_users_username ON users(username)`,
		`CREATE TABLE user_identities (id INTEGER PRIMARY KEY, user_id INTEGER NOT NULL, source TEXT NOT NULL, subject TEXT NOT NULL, created_at DATETIME, last_sign_in_at DATETIME)`,
		`CREATE INDEX idx_user_identities_user_id ON user_identities(user_id)`,
		`CREATE UNIQUE INDEX idx_user_identities_source_subject ON user_identities(source, subject)`,
		`CREATE INDEX idx_user_identities_source ON user_identities(source)`,
		`INSERT INTO users (id, username, role, local_admin) VALUES (1, 'admin', 'admin', 1), (2, 'carol', 'user', 0)`,
		`INSERT INTO user_identities (id, user_id, source, subject) VALUES (1, 2, 'acme', 'corp:9')`,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	return db
}

// indexColumns is the columns of index name in order, empty when it does not
// exist.
func indexColumns(t *testing.T, db *gorm.DB, name string) string {
	t.Helper()
	var cols []struct{ Name string }
	if err := db.Raw(`SELECT name FROM pragma_index_info(?) ORDER BY seqno`, name).Scan(&cols).Error; err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = c.Name
	}
	return strings.Join(out, ",")
}

func indexUnique(t *testing.T, db *gorm.DB, table, name string) bool {
	t.Helper()
	var rows []struct {
		Name   string
		Unique int
	}
	if err := db.Raw(`SELECT name, "unique" FROM pragma_index_list(?)`, table).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Name == name {
			return r.Unique == 1
		}
	}
	t.Fatalf("%s has no index %s", table, name)
	return false
}

// The migration writes the default tenant, puts every existing account and
// link in it, and turns the global unique keys into keys within a tenant;
// applying it again changes nothing and leaves one marker.
func TestTenantsMigrationPutsAccountsAndIdentitiesInTheDefaultTenant(t *testing.T) {
	db := tenantsDB(t)
	m := migrationByName(t, "tenants")
	if m.Version != 254 || LatestMigration() < m.Version {
		t.Fatalf("tenants is migration %d, want 254 at or before the head (%d)", m.Version, LatestMigration())
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	var tenants []Tenant
	if err := db.Order("id").Find(&tenants).Error; err != nil {
		t.Fatal(err)
	}
	if len(tenants) != 1 || tenants[0].ID != DefaultTenantID || tenants[0].Slug != DefaultTenantSlug || tenants[0].Name != "Default" || tenants[0].CreatedAt.IsZero() {
		t.Fatalf("tenants = %+v, want the default tenant only", tenants)
	}
	for _, table := range []string{"users", "user_identities"} {
		var others int64
		if err := db.Raw(`SELECT COUNT(*) FROM ` + table + ` WHERE tenant_id IS NOT 1`).Scan(&others).Error; err != nil {
			t.Fatal(err)
		}
		if others != 0 {
			t.Fatalf("%d rows of %s are outside the default tenant", others, table)
		}
	}
	for name, want := range map[string]string{
		legacyUsernameIndex:       "",
		legacyIdentityIndex:       "",
		legacyIdentitySourceIndex: "",
		tenantUsernameIndex:       "tenant_id,username",
		tenantIdentityIndex:       "tenant_id,source,subject",
		tenantIdentitySourceIndex: "tenant_id,source",
	} {
		if got := indexColumns(t, db, name); got != want {
			t.Fatalf("index %s columns = %q, want %q", name, got, want)
		}
	}
	if !indexUnique(t, db, "users", tenantUsernameIndex) || !indexUnique(t, db, "user_identities", tenantIdentityIndex) {
		t.Fatal("a tenant key is not unique")
	}
	if indexUnique(t, db, "user_identities", tenantIdentitySourceIndex) {
		t.Fatal("the per-source paging index is unique")
	}

	// A username and a (source, subject) pair are unique within a tenant
	// only. Tenant 2 has no row in tenants: nothing creates one yet, and the
	// keys do not depend on it.
	if err := db.Exec(`INSERT INTO users (username, role) VALUES ('carol', 'user')`).Error; err == nil {
		t.Fatal("a second carol in the default tenant was written")
	}
	if err := db.Exec(`INSERT INTO users (id, tenant_id, username, role) VALUES (3, 2, 'carol', 'user')`).Error; err != nil {
		t.Fatalf("carol in another tenant: %v", err)
	}
	if err := db.Exec(`INSERT INTO user_identities (user_id, source, subject) VALUES (1, 'acme', 'corp:9')`).Error; err == nil {
		t.Fatal("a second link of acme corp:9 in the default tenant was written")
	}
	if err := db.Exec(`INSERT INTO user_identities (user_id, tenant_id, source, subject) VALUES (3, 2, 'acme', 'corp:9')`).Error; err != nil {
		t.Fatalf("acme corp:9 in another tenant: %v", err)
	}

	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	var markers, rows int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 1 {
		t.Fatalf("markers=%d err=%v", markers, err)
	}
	if err := db.Model(&Tenant{}).Count(&rows).Error; err != nil || rows != 1 {
		t.Fatalf("tenants after a second run = %d err=%v, want 1", rows, err)
	}
}

// Applying the step itself twice, as a second process racing the first
// start would, finds everything in place and changes nothing.
func TestTenantsMigrationStepIsIdempotent(t *testing.T) {
	db := tenantsDB(t)
	for i := 0; i < 2; i++ {
		if err := db.Transaction(addTenants); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}
	var rows int64
	if err := db.Model(&Tenant{}).Count(&rows).Error; err != nil || rows != 1 {
		t.Fatalf("tenants = %d err=%v, want 1", rows, err)
	}
	if got := indexColumns(t, db, tenantUsernameIndex); got != "tenant_id,username" {
		t.Fatalf("%s columns = %q", tenantUsernameIndex, got)
	}
}

// A failure after the schema change rolls back the table, the columns, the
// index swap and the marker together: the next start repeats the whole step.
func TestTenantsMigrationRollsBackItsStepAndMarker(t *testing.T) {
	db := tenantsDB(t)
	m := migrationByName(t, "tenants")
	failing := m
	failing.Apply = func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		return fmt.Errorf("injected failure after the schema change")
	}
	if err := migrateDB(db, []migration{failing}); err == nil {
		t.Fatal("the injected failure did not fail the migration")
	}
	if db.Migrator().HasTable("tenants") {
		t.Fatal("tenants survived the rollback")
	}
	for _, table := range []string{"users", "user_identities"} {
		if db.Migrator().HasColumn(table, "tenant_id") {
			t.Fatalf("%s.tenant_id survived the rollback", table)
		}
	}
	for name, want := range map[string]string{
		legacyUsernameIndex:       "username",
		legacyIdentityIndex:       "source,subject",
		legacyIdentitySourceIndex: "source",
		tenantUsernameIndex:       "",
		tenantIdentityIndex:       "",
		tenantIdentitySourceIndex: "",
	} {
		if got := indexColumns(t, db, name); got != want {
			t.Fatalf("after the rollback index %s columns = %q, want %q", name, got, want)
		}
	}
	var markers int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error; err != nil || markers != 0 {
		t.Fatalf("markers=%d err=%v, want 0", markers, err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("the retried migration failed: %v", err)
	}
	if got := indexColumns(t, db, tenantIdentityIndex); got != "tenant_id,source,subject" {
		t.Fatalf("after the retry %s columns = %q", tenantIdentityIndex, got)
	}
}

// A new database gets the tenant keys from the earlier migrations' entities
// and the default tenant from migration 254, and never the global keys.
func TestNewDatabaseHasTheDefaultTenantAndTenantKeys(t *testing.T) {
	st, err := Open("file:"+t.Name()+"?mode=memory&cache=shared", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	db := st.DB()
	var tenant Tenant
	if err := db.First(&tenant, DefaultTenantID).Error; err != nil || tenant.Slug != DefaultTenantSlug {
		t.Fatalf("default tenant = %+v err=%v", tenant, err)
	}
	for name, want := range map[string]string{
		legacyUsernameIndex:       "",
		legacyIdentityIndex:       "",
		legacyIdentitySourceIndex: "",
		tenantUsernameIndex:       "tenant_id,username",
		tenantIdentityIndex:       "tenant_id,source,subject",
		tenantIdentitySourceIndex: "tenant_id,source",
	} {
		if got := indexColumns(t, db, name); got != want {
			t.Fatalf("index %s columns = %q, want %q", name, got, want)
		}
	}
}

// One source's links page by id on the per-source index, with no sort of the
// table: a connector's directory sync reads every link of its source.
func TestIdentityPagingUsesTheTenantSourceIndex(t *testing.T) {
	db := tenantsDB(t)
	if err := migrateDB(db, []migration{migrationByName(t, "tenants")}); err != nil {
		t.Fatal(err)
	}
	var plan []struct{ Detail string }
	if err := db.Raw(`EXPLAIN QUERY PLAN SELECT * FROM user_identities WHERE tenant_id = ? AND source = ? AND id > ? ORDER BY id LIMIT ?`,
		DefaultTenantID, "acme", 0, 100).Scan(&plan).Error; err != nil {
		t.Fatal(err)
	}
	var details []string
	for _, p := range plan {
		details = append(details, p.Detail)
	}
	joined := strings.Join(details, " | ")
	if !strings.Contains(joined, tenantIdentitySourceIndex) && !strings.Contains(joined, tenantIdentityIndex) {
		t.Fatalf("paging plan %q uses neither tenant index", joined)
	}
	if strings.Contains(joined, "TEMP B-TREE") {
		t.Fatalf("paging plan %q sorts", joined)
	}
}
