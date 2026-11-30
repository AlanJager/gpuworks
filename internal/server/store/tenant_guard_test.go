package store

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"gorm.io/gorm"
)

// The tenant check of ADR 0089 decision 5. SQLite and dqlite have no
// row-level security, so the store's own tests are what stops a statement on
// a tenant table from leaving its tenant: every database a test opens with
// Open or OpenWith carries callbacks that refuse a statement the store's code
// issues on a tenant table without tenant_id, as a WHERE predicate for a read,
// update or delete and as a column for an insert. The refusal is the
// statement's error, and TestMain fails the package for any refusal a caller
// ignored. Migrations, which run before the callbacks are installed or under
// migrateDB (with the recorded schema of migration_snapshot.go that empty
// in-memory stores replay), and statements the test files issue themselves
// are not checked:
// the first are not request paths, the second are not the code under test.

// tenantTables are the tables whose rows belong to a tenant. The list only
// grows (ADR 0089 decision 5).
var tenantTables = []string{"users", "user_identities"}

var tenantTableRef = regexp.MustCompile("(?i)\\b(?:from|join|into|update)\\s+[`\"]?(" + strings.Join(tenantTables, "|") + ")[`\"]?(?:[\\s,()]|$)")

var tenantWhere = regexp.MustCompile(`(?i)\swhere\s`)

// insertColumns is an insert's column list; gorm may name tenant_id again in
// RETURNING when it leaves a defaulted column out, which is not an assignment.
var insertColumns = regexp.MustCompile(`(?is)^insert\s+into\s+\S+\s*\(([^)]*)\)`)

// checkTestCode is the session setting that makes the check look at a test
// file's own statements too, for the test that proves the check works.
const checkTestCode = "tenant_guard:check_test_code"

var tenantRefusals struct {
	sync.Mutex
	list []string
}

func init() { openedHook = installTenantGuard }

func TestMain(m *testing.M) {
	code := m.Run()
	tenantRefusals.Lock()
	refused := tenantRefusals.list
	tenantRefusals.Unlock()
	if len(refused) > 0 {
		fmt.Fprintf(os.Stderr, "statements on a tenant table without its tenant (ADR 0089):\n  %s\n", strings.Join(refused, "\n  "))
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

func installTenantGuard(db *gorm.DB) {
	cb := db.Callback()
	for _, err := range []error{
		// gorm writes a zero TenantID as the column default, so an insert of a
		// row is checked on the row before gorm fills it, not on its SQL.
		cb.Create().Before("gorm:create").Register("tenant_guard:create", checkTenantInsert),
		cb.Query().After("gorm:query").Register("tenant_guard:query", checkTenantStatement),
		cb.Update().After("gorm:update").Register("tenant_guard:update", checkTenantStatement),
		cb.Delete().After("gorm:delete").Register("tenant_guard:delete", checkTenantStatement),
		// A raw statement carries its SQL before it runs, so it is checked
		// before: refused after gorm:row, its open rows would never be closed
		// and would hold the single writer connection.
		cb.Row().Before("gorm:row").Register("tenant_guard:row", checkTenantStatement),
		cb.Raw().Before("gorm:raw").Register("tenant_guard:raw", checkTenantStatement),
	} {
		if err != nil {
			panic(err)
		}
	}
}

func checkTenantStatement(tx *gorm.DB) {
	sql := tx.Statement.SQL.String()
	if !tenantTableRef.MatchString(sql) || carriesTenant(sql) {
		return
	}
	refuseTenantStatement(tx, sql)
}

// checkTenantInsert refuses an insert of rows into a tenant table that leave
// TenantID zero.
func checkTenantInsert(tx *gorm.DB) {
	st := tx.Statement
	if st.Schema == nil || !slices.Contains(tenantTables, st.Schema.Table) {
		return
	}
	field := st.Schema.LookUpField("TenantID")
	if field == nil {
		refuseTenantStatement(tx, "INSERT INTO "+st.Schema.Table+" without a tenant_id column")
		return
	}
	rows := []reflect.Value{st.ReflectValue}
	if k := st.ReflectValue.Kind(); k == reflect.Slice || k == reflect.Array {
		rows = rows[:0]
		for i := 0; i < st.ReflectValue.Len(); i++ {
			rows = append(rows, reflect.Indirect(st.ReflectValue.Index(i)))
		}
	}
	for _, row := range rows {
		if _, zero := field.ValueOf(st.Context, row); zero {
			refuseTenantStatement(tx, "INSERT INTO "+st.Schema.Table+" of a row without its tenant")
			return
		}
	}
}

func refuseTenantStatement(tx *gorm.DB, sql string) {
	forced, _ := tx.Get(checkTestCode)
	where, checked := statementIssuer(forced == true)
	if !checked {
		return
	}
	refusal := fmt.Sprintf("%s: %s", where, sql)
	if forced != true {
		tenantRefusals.Lock()
		tenantRefusals.list = append(tenantRefusals.list, refusal)
		tenantRefusals.Unlock()
	}
	_ = tx.AddError(fmt.Errorf("%w: %s", errTenantMissing, refusal))
}

var errTenantMissing = errors.New("statement on a tenant table without tenant_id (ADR 0089)")

// carriesTenant reports whether sql names tenant_id where it scopes the
// statement: in an insert's columns, otherwise after WHERE. A SELECT that
// only lists the column, or an UPDATE that sets it without a predicate,
// does not.
func carriesTenant(sql string) bool {
	trimmed := strings.TrimSpace(sql)
	if len(trimmed) >= 6 && strings.EqualFold(trimmed[:6], "insert") {
		cols := insertColumns.FindStringSubmatch(trimmed)
		return cols != nil && strings.Contains(cols[1], "tenant_id")
	}
	loc := tenantWhere.FindStringIndex(trimmed)
	return loc != nil && strings.Contains(trimmed[loc[1]:], "tenant_id")
}

// statementIssuer is the first frame below gorm and the check, and whether
// the check applies to it: not to a test file (unless forced) and not to a
// migration.
func statementIssuer(includeTests bool) (string, bool) {
	pcs := make([]uintptr, 48)
	n := runtime.Callers(2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	where := ""
	for {
		f, more := frames.Next()
		if migrationFrame(f) {
			return "", false
		}
		if where == "" && !ignoredFrame(f.Function) {
			if strings.HasSuffix(f.File, "_test.go") && !includeTests {
				return "", false
			}
			where = fmt.Sprintf("%s:%d (%s)", f.File, f.Line, f.Function)
		}
		if !more {
			break
		}
	}
	return where, where != ""
}

// migrationFrame reports whether f is the migration path: migrateDB and
// applyMigration, and the recorded schema an empty in-memory store replays
// (migration_snapshot.go), which dumps whole tables to build that record.
func migrationFrame(f runtime.Frame) bool {
	return strings.Contains(f.Function, ".migrateDB") || strings.Contains(f.Function, ".applyMigration") ||
		strings.HasSuffix(f.File, "/migration_snapshot.go")
}

func ignoredFrame(function string) bool {
	for _, prefix := range []string{"gorm.io/", "github.com/glebarez/", "database/sql", "runtime."} {
		if strings.HasPrefix(function, prefix) {
			return true
		}
	}
	return strings.Contains(function, "store.checkTenant") || strings.Contains(function, "store.refuseTenantStatement") ||
		strings.Contains(function, "store.statementIssuer")
}

// The check refuses statements on the tenant tables that leave the tenant
// out, on the writer and on the read pool, and lets the scoped ones through.
// Without the callbacks every refused statement here would succeed.
func TestTenantGuardRefusesStatementsWithoutTheTenant(t *testing.T) {
	st := openFileBackedTestStore(t)
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	// A fresh session for every statement: a refused statement's error
	// stays on the instance it was chained from.
	checkedOn := func(db *gorm.DB) func() *gorm.DB {
		return func() *gorm.DB { return db.Session(&gorm.Session{NewDB: true}).Set(checkTestCode, true) }
	}
	for name, db := range map[string]*gorm.DB{"writer": st.db, "reader": st.reader()} {
		checked := checkedOn(db)
		var u User
		if err := checked().Where("username = ?", "admin").First(&u).Error; !errors.Is(err, errTenantMissing) {
			t.Fatalf("%s: an unscoped read = %v, want the tenant refusal", name, err)
		}
		if err := tenantUsers(checked(), DefaultTenantID).Where("username = ?", "admin").First(&u).Error; err != nil {
			t.Fatalf("%s: a scoped read was refused: %v", name, err)
		}
		var listed []User
		if err := checked().Select("id", "tenant_id").Find(&listed).Error; !errors.Is(err, errTenantMissing) {
			t.Fatalf("%s: a read that only selects tenant_id = %v, want the tenant refusal", name, err)
		}
		var n int64
		if err := checked().Model(&UserIdentity{}).Count(&n).Error; !errors.Is(err, errTenantMissing) {
			t.Fatalf("%s: an unscoped count of identities = %v, want the tenant refusal", name, err)
		}
		var raw int64
		if err := checked().Raw(`SELECT COUNT(*) FROM users`).Scan(&raw).Error; !errors.Is(err, errTenantMissing) {
			t.Fatalf("%s: an unscoped raw read = %v, want the tenant refusal", name, err)
		}
	}
	checked := checkedOn(st.db)
	if err := checked().Create(&User{Username: "nobody", Role: "user"}).Error; !errors.Is(err, errTenantMissing) {
		t.Fatalf("an insert without its tenant = %v, want the tenant refusal", err)
	}
	if err := checked().Create(&User{TenantID: DefaultTenantID, Username: "somebody", Role: "user"}).Error; err != nil {
		t.Fatalf("an insert with its tenant was refused: %v", err)
	}
	batch := []UserIdentity{{UserID: 1, TenantID: DefaultTenantID, Source: "acme", Subject: "a"}, {UserID: 1, Source: "acme", Subject: "b"}}
	if err := checked().Create(&batch).Error; !errors.Is(err, errTenantMissing) {
		t.Fatalf("a batch with one row without its tenant = %v, want the tenant refusal", err)
	}
	if err := checked().Exec(`INSERT INTO users (username, role) VALUES ('raw', 'user')`).Error; !errors.Is(err, errTenantMissing) {
		t.Fatalf("a raw insert without tenant_id = %v, want the tenant refusal", err)
	}
	if err := checked().Model(&User{}).Where("username = ?", "somebody").Update("tenant_id", 2).Error; !errors.Is(err, errTenantMissing) {
		t.Fatalf("moving a row without a tenant predicate = %v, want the tenant refusal", err)
	}
	if err := checked().Exec(`DELETE FROM user_identities WHERE id = 1`).Error; !errors.Is(err, errTenantMissing) {
		t.Fatalf("an unscoped raw delete = %v, want the tenant refusal", err)
	}
	// Other tables are not checked.
	var nodes int64
	if err := checked().Model(&Node{}).Count(&nodes).Error; err != nil {
		t.Fatalf("a read of another table was refused: %v", err)
	}
}

// The check reads the issuing frame: the store's code is checked, a test
// file's own statement is not, and neither is a migration.
func TestTenantGuardChecksTheStoresOwnStatements(t *testing.T) {
	if !carriesTenant("SELECT * FROM `users` WHERE tenant_id = 1 AND id = 2") ||
		carriesTenant("SELECT `tenant_id` FROM `users` WHERE id = 2") ||
		carriesTenant("UPDATE `users` SET `tenant_id`=2 WHERE id = 2") ||
		!carriesTenant("INSERT INTO `users` (`tenant_id`,`username`) VALUES (1,'a')") ||
		carriesTenant("INSERT INTO `users` (`username`) VALUES ('a')") ||
		carriesTenant("INSERT INTO `users` (`username`) VALUES ('a') RETURNING `id`,`tenant_id`") ||
		!carriesTenant("INSERT INTO `users` (`tenant_id`,`username`) VALUES (1,'a') RETURNING `id`") {
		t.Fatal("carriesTenant misreads a statement")
	}
	if !tenantTableRef.MatchString("SELECT count(*) FROM `user_identities` WHERE source = 'a'") ||
		tenantTableRef.MatchString("SELECT * FROM `management_sessions` WHERE user_id = 1") ||
		tenantTableRef.MatchString("SELECT * FROM `users_archive`") {
		t.Fatal("tenantTableRef misreads a table")
	}
	st := newTestStore(t)
	t.Cleanup(func() { _ = st.Close() })
	var u User
	// A test file's own unscoped read is not the code under test.
	if err := st.db.Where("id = ?", 1).Find(&u).Error; err != nil {
		t.Fatalf("a test file's own read was refused: %v", err)
	}
	if _, ok := statementIssuer(false); ok {
		t.Fatal("a statement issued from a test file was checked")
	}
	if where, ok := statementIssuer(true); !ok || !strings.Contains(where, "tenant_guard_test.go") {
		t.Fatalf("the forced issuer = %q, %v", where, ok)
	}
}
