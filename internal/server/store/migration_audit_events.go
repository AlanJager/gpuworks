package store

import "gorm.io/gorm"

// AuditMarker is the core version marker of the audit events (ADR 0104
// decision 1). Migration 320 writes it at AuditMarkerVersion in the
// transaction that creates audit_events, so a release from v26.12.0 on that
// does not know it refuses to start (PLUGIN_STATE_TOO_NEW) instead of serving
// writes it does not record. A new canonical encoding raises it (decision 9).
// It is never deleted or lowered. compat.CoreMarkers lists it, and a test
// keeps the two equal.
const (
	AuditMarker        = "audit"
	AuditMarkerVersion = 1
)

// auditEventsDDL is audit_events as migration 320 creates it (ADR 0104
// decisions 1 and 9): typed columns, no JSON; the id written by the chained
// insert, not by the database (an INTEGER PRIMARY KEY without AUTOINCREMENT
// is the rowid, so the secondary indexes carry it); tenant_id NOT NULL with
// its CHECK and no default (ADR 0094 decision 6); the text columns within
// their byte limits (auditTextLimits); the hashes 32 bytes; and anchor_hash
// on the trim's anchors and only there.
const auditEventsDDL = "CREATE TABLE `audit_events` (" +
	"`id` integer PRIMARY KEY," +
	"`at` integer NOT NULL," +
	"`tenant_id` integer NOT NULL," +
	"`actor_kind` text NOT NULL," +
	"`actor_user_id` integer," +
	"`actor_name` text NOT NULL," +
	"`on_behalf_of` text," +
	"`action` text NOT NULL," +
	"`object_kind` text," +
	"`object_id` text," +
	"`object_name` text," +
	"`result` text NOT NULL," +
	"`code` text," +
	"`request_id` text," +
	"`client_addr` text," +
	"`peer_addr` text," +
	"`credential_ref` text," +
	"`hash_version` integer NOT NULL," +
	"`prev_hash` blob NOT NULL," +
	"`hash` blob NOT NULL," +
	"`anchor_hash` blob," +
	"CONSTRAINT `chk_audit_events_anchor` CHECK ((action = 'audit.trim') = (anchor_hash IS NOT NULL))," +
	"CONSTRAINT `chk_audit_events_actor_kind` CHECK (actor_kind IN ('session', 'platform_token', 'api_key', 'system', 'extension'))," +
	"CONSTRAINT `chk_audit_events_code` CHECK ((result = 'ok') = (code IS NULL))," +
	"CONSTRAINT `chk_audit_events_hashes` CHECK (hash_version >= 1 AND length(prev_hash) = 32 AND length(hash) = 32 AND (anchor_hash IS NULL OR length(anchor_hash) = 32))," +
	"CONSTRAINT `chk_audit_events_result` CHECK (result IN ('ok', 'refused', 'failed'))," +
	"CONSTRAINT `chk_audit_events_tenant_id` CHECK (tenant_id > 0)," +
	"CONSTRAINT `chk_audit_events_text` CHECK (" +
	"length(CAST(actor_name AS BLOB)) <= 64 AND length(CAST(on_behalf_of AS BLOB)) <= 64 AND " +
	"length(CAST(action AS BLOB)) <= 128 AND length(CAST(object_kind AS BLOB)) <= 32 AND " +
	"length(CAST(object_id AS BLOB)) <= 128 AND length(CAST(object_name AS BLOB)) <= 255 AND " +
	"length(CAST(code AS BLOB)) <= 64 AND length(CAST(request_id AS BLOB)) <= 128 AND " +
	"length(CAST(client_addr AS BLOB)) <= 64 AND length(CAST(peer_addr AS BLOB)) <= 64 AND " +
	"length(CAST(credential_ref AS BLOB)) <= 64))"

// auditEventsIndexes are the seven indexes of ADR 0104 decision 8, by name:
// a tenant's list and time range; the cross-tenant view's and the export's
// start and end; one actor's events; a tenant's events by action and by
// object; and a platform administrator's reads by client address and by
// credential. The id is the rowid every index carries, so ordering by
// (at, id) needs no further column; the trim walks the primary key.
var auditEventsIndexes = []struct{ name, columns string }{
	{"idx_audit_events_tenant_at", "`tenant_id`,`at`"},
	{"idx_audit_events_at", "`at`"},
	{"idx_audit_events_actor_at", "`actor_user_id`,`at`"},
	{"idx_audit_events_tenant_action_at", "`tenant_id`,`action`,`at`"},
	{"idx_audit_events_tenant_object_at", "`tenant_id`,`object_kind`,`object_id`,`at`"},
	{"idx_audit_events_client_at", "`client_addr`,`at`"},
	{"idx_audit_events_credential_at", "`credential_ref`,`at`"},
}

// addAuditEvents creates audit_events with its indexes and writes the audit
// marker, in the migration's transaction (ADR 0104 decision 1). A table
// already there was created by an earlier run and is left alone; the indexes
// are created if missing.
func addAuditEvents(db *gorm.DB) error {
	if !db.Migrator().HasTable("audit_events") {
		if err := db.Exec(auditEventsDDL).Error; err != nil {
			return err
		}
	}
	for _, ix := range auditEventsIndexes {
		if err := db.Exec("CREATE INDEX IF NOT EXISTS `" + ix.name + "` ON `audit_events`(" + ix.columns + ")").Error; err != nil {
			return err
		}
	}
	return writeCoreMarker(db, AuditMarker, AuditMarkerVersion)
}
