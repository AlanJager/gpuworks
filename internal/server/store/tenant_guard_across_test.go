//go:build tenantguard

package store

import "testing"

// Run with the tag that compiles the check in, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestTenantGuardCrossTenant ./internal/server/store/

// The cross-tenant handle reads and deletes every tenant's rows, in raw
// SQL, joins and subqueries too, because each of its call sites is listed
// by function (scripts/arch-constraints.md). It never writes a
// tenant-owned or child table in raw SQL, however the table is named, and
// raw SQL of it that names one has no comment; it updates such rows only
// through GORM, and a clause of it writes no other table and replaces no
// conflicting row. From a
// tenant handle the same forms stay refused.
func TestTenantGuardCrossTenantHandleReadsEveryTenantButNeverInserts(t *testing.T) {
	st, first, _ := openChildFixture(t)
	across := func() crossTenantDB { return acrossTenants(probeTenantGuard(st.db)) }
	h := probeTenantGuard(first.db())
	var n int64

	passed(t, "a raw count of a tenant-owned table", across().db.Raw("SELECT count(*) FROM fixture_deployments").Scan(&n).Error)
	if n != 2 {
		t.Fatalf("the raw count read %d deployments, want both tenants' 2", n)
	}
	passed(t, "a raw read of a child joined to its parent", across().db.Raw(
		"SELECT count(*) FROM fixture_events JOIN fixture_deployments ON fixture_deployments.id = fixture_events.deployment_id").Scan(&n).Error)
	if n != 2 {
		t.Fatalf("the raw join read %d events, want 2", n)
	}
	passed(t, "a raw delete of a child", across().db.Exec("DELETE FROM fixture_events WHERE deployment_id = ?", 4).Error)
	passed(t, "a GORM join onto a tenant-owned table", across().db.Model(&fixtureEvent{}).
		Joins("JOIN fixture_deployments ON fixture_deployments.id = fixture_events.deployment_id").Count(&n).Error)
	passed(t, "a subquery on a tenant-owned table", across().db.Model(&fixtureEvent{}).
		Where("deployment_id IN (?)", across().db.Model(&fixtureDeployment{}).Select("id")).Count(&n).Error)
	passed(t, "a tenant-owned table under an alias", across().db.Table("fixture_deployments AS d").Count(&n).Error)
	if err := st.DB().Exec("CREATE TABLE guard_copies (id integer)").Error; err != nil {
		t.Fatal(err)
	}
	passed(t, "an INSERT ... SELECT into a platform table", across().db.Exec("INSERT INTO guard_copies (id) SELECT id FROM fixture_deployments").Error)

	passed(t, "an update of a platform table that reads a tenant-owned one", across().db.Exec("UPDATE guard_copies SET id = id WHERE id IN (SELECT id FROM fixture_deployments)").Error)

	// No raw write of a tenant-owned or child table, however the table is
	// written: with a schema, in any quotes, in single quotes (which SQLite
	// reads as the name there), right after the keyword.
	for _, sql := range []string{
		"INSERT INTO fixture_deployments (id, tenant_id, state) VALUES (9, 1, 'x')",
		"INSERT INTO `fixture_events` (deployment_id, kind) VALUES (1, 'x')",
		"INSERT INTO fixture_events (deployment_id, kind) SELECT id, 'x' FROM fixture_deployments",
		"WITH d AS (SELECT id FROM fixture_deployments) INSERT INTO fixture_events (deployment_id, kind) SELECT id, 'x' FROM d",
		"REPLACE INTO fixture_events (id, deployment_id, kind) VALUES (1, 1, 'x')",
		"UPDATE nodes SET name = name; INSERT INTO fixture_events (deployment_id) VALUES (1)",
		"INSERT INTO main.fixture_deployments (id, tenant_id, state) VALUES (10, 1, 'x')",
		`INSERT INTO "main"."fixture_deployments" (id, tenant_id, state) VALUES (11, 1, 'x')`,
		`INSERT INTO"fixture_deployments" (id, tenant_id, state) VALUES (13, 1, 'x')`,
		"INSERT INTO 'fixture_deployments' (id, tenant_id, state) VALUES (20, 1, 'x')",
		"INSERT INTO main.fixture_events (deployment_id, kind) VALUES (1, 'x')",
		"UPDATE fixture_events SET kind = 'b' WHERE kind = 'a'",
		"UPDATE fixture_deployments SET state = 'x' WHERE tenant_id = 2",
		"UPDATE fixture_deployments SET tenant_id = 2 WHERE id = 1",
		"UPDATE main.fixture_deployments SET state = 'x', tenant_id = 2 WHERE id = 1",
		`UPDATE"fixture_deployments" SET tenant_id = 2 WHERE id = 1`,
		"UPDATE[fixture_deployments] SET tenant_id = 2 WHERE id = 1",
		"UPDATE'fixture_deployments' SET tenant_id = 2 WHERE id = 1",
		"UPDATE 'fixture_deployments' SET tenant_id = 2 WHERE id = 1",
		"UPDATE OR REPLACE fixture_deployments SET state = 'x' WHERE id = 1",
		`UPDATE OR REPLACE"fixture_deployments" SET state = 'x' WHERE id = 1`,
		"UPDATE OR IGNORE fixture_deployments SET state = 'x' WHERE id = 2",
		`UPDATE fixture_deployments SET state = "from", tenant_id = 2 WHERE id = 1`,
		"UPDATE fixture_events SET kind = (SELECT 'z' WHERE 1), deployment_id = 4 WHERE deployment_id = 1",
		"UPDATE fixture_deployments SET rowid = 99 WHERE id = 1",
	} {
		refused(t, sql, across().db.Exec(sql).Error)
	}
	// Raw SQL that names one has no comment: a quote in a comment would
	// hide the rest of the statement from the check.
	for _, sql := range []string{
		"INSERT INTO/**/fixture_deployments (id, tenant_id, state) VALUES (12, 1, 'x')",
		"INSERT INTO -- c\n fixture_deployments (id, tenant_id, state) VALUES (14, 1, 'x')",
		"UPDATE fixture_deployments /* ' */ SET tenant_id = 2 /* ' */ WHERE id = 1",
		"INSERT INTO /*'*/ fixture_deployments (id, tenant_id, state) VALUES (30, 1, 'x') --'",
		"UPDATE fixture_events SET kind = 'q' -- the deployment's parent\n, deployment_id = 4 WHERE deployment_id = 1",
		"SELECT count(*) FROM fixture_deployments -- all of them",
	} {
		refused(t, sql, across().db.Exec(sql).Error)
	}
	passed(t, "a comment in raw SQL naming no guarded table", across().db.Exec("UPDATE guard_copies SET id = id -- platform").Error)
	refused(t, "a GORM insert", across().db.Create(&fixtureDeployment{ID: 9, TenantID: 1}).Error)
	var changed int64
	if err := st.DB().Raw("SELECT count(*) FROM fixture_deployments WHERE id >= 9 OR (id = 1 AND tenant_id <> 1)").Scan(&changed).Error; err != nil || changed != 0 {
		t.Fatalf("%d rows were inserted or moved past the check (%v)", changed, err)
	}

	// An update goes through GORM.
	passed(t, "an update of another column", across().db.Model(&fixtureDeployment{}).Where("id = ?", 1).Update("state", "stopped").Error)
	passed(t, "an update of every tenant's child rows", across().db.Model(&fixtureEvent{}).Where("kind = ?", "a").Update("kind", "b").Error)

	// The tenant handle still may not.
	refused(t, "a raw read from a tenant handle", h.Raw("SELECT count(*) FROM fixture_deployments").Scan(&n).Error)
	refused(t, "a join from a tenant handle", h.Model(&fixtureDeployment{}).Where("tenant_id = ?", DefaultTenantID).
		Joins("JOIN fixture_keys ON fixture_keys.id = fixture_deployments.id").Count(&n).Error)
}
