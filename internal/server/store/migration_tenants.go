package store

import (
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/version"
)

// TenancyMarker is the core version marker of the tenant (ADR 0094
// decision 7.4). Migration 257 writes it at TenancyMarkerVersion in its own
// transaction, so every database whose account tables carry a tenant has
// it, and a release from v26.12.0 on that does not know it refuses to start
// (PLUGIN_STATE_TOO_NEW) instead of failing every account insert on the
// NOT NULL tenant_id. Creating the first other tenant raises it to 2; it is
// never deleted or lowered. compat.CoreMarkers lists it, and a test keeps
// the two equal.
const (
	TenancyMarker        = "tenancy"
	TenancyMarkerVersion = 1
)

// Index names migration 257 replaces and adds (ADR 0094).
const (
	legacyUsernameIndex       = "idx_users_username"
	tenantUsernameIndex       = "idx_users_tenant_username"
	tenantUsersIndex          = "idx_users_tenant"
	legacyIdentityIndex       = "idx_user_identities_source_subject"
	tenantIdentityIndex       = "idx_user_identities_tenant_source_subject"
	legacyIdentitySourceIndex = "idx_user_identities_source"
	tenantIdentitySourceIndex = "idx_user_identities_tenant_source"
)

// addTenants creates tenants with the default tenant and gives users and
// user_identities their tenant (ADR 0094 decisions 2, 3 and 6) by
// rebuilding both tables rather than adding a column: SQLite can only add a
// NOT NULL column with a default, and that default would stay on upgraded
// databases, so an insert that forgot its tenant would land in the default
// tenant there while failing on a new database. Rebuilt, every database has
// the same table: tenant_id NOT NULL with its CHECK and no default, and the
// account keys unique within a tenant. users is built from its frozen shape
// at this migration (usersV257), so the later lock columns come from
// migration 261 on every database. Neither table is referenced by a foreign
// key.
func addTenants(db *gorm.DB) error {
	if err := db.AutoMigrate(&Tenant{}); err != nil {
		return err
	}
	if err := db.Exec(`INSERT INTO tenants (id, slug, name, created_at) SELECT ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM tenants WHERE id = ?)`,
		DefaultTenantID, DefaultTenantSlug, "Default", time.Now().UTC(), DefaultTenantID).Error; err != nil {
		return err
	}
	if err := rebuildWithTenant(db, "users", &usersV257{}); err != nil {
		return err
	}
	if err := rebuildWithTenant(db, "user_identities", &UserIdentity{}); err != nil {
		return err
	}
	return writeTenancyMarker(db)
}

// writeTenancyMarker records TenancyMarker at TenancyMarkerVersion.
func writeTenancyMarker(db *gorm.DB) error {
	return writeCoreMarker(db, TenancyMarker, TenancyMarkerVersion)
}

// writeCoreMarker records the core marker name at least at v, written by
// this build, in the caller's transaction (ADR 0071 decision 16). A marker
// of that name at v or above is left as it is: a version is never lowered,
// and the build that wrote it stays named.
func writeCoreMarker(db *gorm.DB, name string, v int) error {
	return db.Exec(`INSERT INTO plugin_markers (name, version, written_by, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET version = excluded.version, written_by = excluded.written_by, updated_at = excluded.updated_at
		WHERE plugin_markers.version < excluded.version`,
		name, v, version.Version, time.Now().UTC()).Error
}

// tenantCheck names the CHECK on a table's tenant_id, as GORM names the
// entities' `check:tenant_id > 0` tag.
func tenantCheck(table string) string { return "chk_" + table + "_tenant_id" }

// rebuildWithTenant replaces table with one built from model, which carries
// tenant_id, and copies every row into the default tenant, keeping the
// table's AUTOINCREMENT record (keepIDSequence). A table that
// already has tenant_id was rebuilt by an earlier run and is left alone; a
// missing table has nothing to rebuild (a new database creates it from the
// entity in its own migration). It runs inside the migration's transaction,
// so a failure leaves the old table as it was.
func rebuildWithTenant(db *gorm.DB, table string, model any) error {
	m := db.Migrator()
	if !m.HasTable(table) || m.HasColumn(table, "tenant_id") {
		return nil
	}
	var columns []string
	if err := db.Raw(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table).Scan(&columns).Error; err != nil {
		return err
	}
	old := table + "_before_tenants"
	if err := db.Exec("ALTER TABLE `" + table + "` RENAME TO `" + old + "`").Error; err != nil {
		return err
	}
	// The renamed table keeps its indexes; their names would clash with the
	// ones the new table gets.
	var indexes []string
	if err := db.Raw(`SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = ? AND sql IS NOT NULL`, old).Scan(&indexes).Error; err != nil {
		return err
	}
	for _, name := range indexes {
		if err := db.Exec("DROP INDEX `" + name + "`").Error; err != nil {
			return err
		}
	}
	if err := createTableStably(db, table, model); err != nil {
		return err
	}
	quoted := make([]string, len(columns))
	for i, c := range columns {
		quoted[i] = "`" + c + "`"
	}
	list := strings.Join(quoted, ", ")
	if err := db.Exec("INSERT INTO `"+table+"` (`tenant_id`, "+list+") SELECT ?, "+list+" FROM `"+old+"`", DefaultTenantID).Error; err != nil {
		return err
	}
	if err := keepIDSequence(db, old, table); err != nil {
		return err
	}
	return db.Exec("DROP TABLE `" + old + "`").Error
}

// keepIDSequence carries the AUTOINCREMENT record of the renamed table old
// over to its rebuilt table. AUTOINCREMENT never hands out an id twice, even
// the id of a deleted row: sqlite_sequence keeps the highest one given. The
// rename moved that record to the old name, and the copy only sets the new
// table's to the highest id still present, so without this the next account
// could take the id of a deleted one, and with it the API keys, platform
// tokens and usage still recorded under that id.
func keepIDSequence(db *gorm.DB, old, table string) error {
	var sequences int64
	if err := db.Raw(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'sqlite_sequence'`).Scan(&sequences).Error; err != nil || sequences == 0 {
		return err
	}
	var given []int64
	if err := db.Raw(`SELECT seq FROM sqlite_sequence WHERE name = ?`, old).Scan(&given).Error; err != nil || len(given) == 0 {
		return err
	}
	if err := db.Exec(`UPDATE sqlite_sequence SET seq = ? WHERE name = ? AND seq < ?`, given[0], table, given[0]).Error; err != nil {
		return err
	}
	return db.Exec(`INSERT INTO sqlite_sequence (name, seq) SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = ?)`, table, given[0], table).Error
}

// createTableStably creates table from model as GORM would, then rewrites it
// with its CHECK constraints in name order. GORM builds the CHECKs from a map
// (Schema.ParseCheckConstraints), so the same entity can come out with them
// in either order; the schema record the in-memory stores replay, and the
// comparison of new and upgraded databases, need one text. The table is
// still empty here, so dropping and recreating it costs nothing.
func createTableStably(db *gorm.DB, table string, model any) error {
	if err := db.Migrator().CreateTable(model); err != nil {
		return err
	}
	var ddl string
	if err := db.Raw(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&ddl).Error; err != nil {
		return err
	}
	stable := sortedCheckConstraints(ddl)
	if stable == ddl {
		return nil
	}
	var indexes []string
	if err := db.Raw(`SELECT sql FROM sqlite_master WHERE type = 'index' AND tbl_name = ? AND sql IS NOT NULL ORDER BY name`, table).Scan(&indexes).Error; err != nil {
		return err
	}
	if err := db.Exec("DROP TABLE `" + table + "`").Error; err != nil {
		return err
	}
	for _, stmt := range append([]string{stable}, indexes...) {
		if err := db.Exec(stmt).Error; err != nil {
			return err
		}
	}
	return nil
}

// sortedCheckConstraints orders a CREATE TABLE's trailing CONSTRAINT clauses
// by their text, which starts with the constraint's name.
func sortedCheckConstraints(ddl string) string {
	i := strings.Index(ddl, ",CONSTRAINT ")
	if i < 0 || !strings.HasSuffix(ddl, ")") {
		return ddl
	}
	parts := strings.Split(ddl[i+len(",CONSTRAINT "):len(ddl)-1], ",CONSTRAINT ")
	slices.Sort(parts)
	return ddl[:i] + ",CONSTRAINT " + strings.Join(parts, ",CONSTRAINT ") + ")"
}
