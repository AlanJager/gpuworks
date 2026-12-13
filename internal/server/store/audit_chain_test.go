package store

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

var updateAuditGolden = flag.Bool("update-audit-golden", false, "rewrite testdata/audit_encoding_v1.golden")

func strp(s string) *string { return &s }

// auditFixtureRow is the fixed row the encoding golden pins: every nullable
// column set but peer_addr and anchor_hash, an empty on_behalf_of (which
// encodes apart from NULL) and a non-ASCII name.
func auditFixtureRow() *AuditEvent {
	user := uint(7)
	return &AuditEvent{
		ID: 42, At: 1_796_000_000_123, TenantID: 3,
		ActorKind: AuditActorSession, ActorUserID: &user, ActorName: "zoë",
		OnBehalfOf: strp(""), Action: "deployments.delete",
		ObjectKind: strp("deployment"), ObjectID: strp("12"), ObjectName: strp("qwen-7b"),
		Result: AuditResultRefused, Code: strp("ACTION_NOT_ALLOWED"),
		RequestID: strp("r1a2b3c4d-17"), ClientAddr: strp("203.0.113.9"), CredentialRef: strp("s:0123456789ab"),
		HashVersion: 1, PrevHash: bytes.Repeat([]byte{0xab}, 32),
	}
}

// The canonical encoding version 1 and the hash of a fixed row are pinned
// byte for byte: an outside verifier is written against them, so they never
// change (ADR 0104 decision 9). Rewrite only for a new version:
//
//	go test -tags tenantguard ./internal/server/store -run TestAuditEncodingV1IsPinned -update-audit-golden
func TestAuditEncodingV1IsPinned(t *testing.T) {
	row := auditFixtureRow()
	enc := auditEncodingV1(row)
	sum, err := auditLinkHash(row.PrevHash, row)
	if err != nil {
		t.Fatal(err)
	}
	got := "encoding " + hex.EncodeToString(enc) + "\nhash " + hex.EncodeToString(sum) + "\n"
	path := filepath.Join("testdata", "audit_encoding_v1.golden")
	if *updateAuditGolden {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("encoding v1 changed:\n got %s\nwant %s", got, want)
	}
	// The layout, read back: version byte, then id, at and tenant as 8
	// bytes each.
	if enc[0] != 1 || !bytes.Equal(enc[1:9], []byte{0, 0, 0, 0, 0, 0, 0, 42}) || !bytes.Equal(enc[17:25], []byte{0, 0, 0, 0, 0, 0, 0, 3}) {
		t.Fatalf("encoding starts %x", enc[:25])
	}
	// NULL and the empty text encode differently.
	other := auditFixtureRow()
	other.OnBehalfOf = nil
	if bytes.Equal(auditEncodingV1(other), enc) {
		t.Fatal("an empty on_behalf_of encodes as NULL")
	}
}

// A row hashed with a version this build does not know is refused, not
// hashed as version 1.
func TestAuditLinkHashRefusesAnUnknownVersion(t *testing.T) {
	row := auditFixtureRow()
	row.HashVersion = 2
	if _, err := auditLinkHash(row.PrevHash, row); !errors.Is(err, errAuditHashVersion) {
		t.Fatalf("err = %v, want errAuditHashVersion", err)
	}
}

// A row links when its prev_hash is the expected one and its hash is its
// contents'; a row of an unknown hash version does not link, so
// verification reports a break there rather than failing.
//
//	go test -tags tenantguard ./internal/server/store -run '^TestAuditRowLinks$' -count=1
func TestAuditRowLinks(t *testing.T) {
	row := auditFixtureRow()
	sum, err := auditLinkHash(row.PrevHash, row)
	if err != nil {
		t.Fatal(err)
	}
	row.Hash = sum
	if !auditRowLinks(row, row.PrevHash) {
		t.Fatal("a row with its own hash after the expected one does not link")
	}
	if auditRowLinks(row, []byte("another")) {
		t.Fatal("a row after another hash links")
	}
	changed := *row
	changed.ActorName = "mallory"
	if auditRowLinks(&changed, row.PrevHash) {
		t.Fatal("a changed row links")
	}
	unknown := *row
	unknown.HashVersion = 2
	if auditRowLinks(&unknown, row.PrevHash) {
		t.Fatal("a row of an unknown hash version links")
	}
}

// appendTestAudit appends n events in their own transactions, alternating
// two tenants, and returns them as stored.
func appendTestAudit(t *testing.T, s *Store, n int) []AuditEvent {
	t.Helper()
	ensureTestTenant(t, s, 2)
	for i := 0; i < n; i++ {
		row := &AuditEvent{TenantID: TenantID(1 + i%2), At: int64(1_000 + i), ActorKind: AuditActorSystem,
			ActorName: AuditSourceSeed, Action: "nodes.update", ObjectKind: strp("node"), ObjectID: strp(fmt.Sprint(i)),
			Result: AuditResultOK}
		if err := s.db.Transaction(func(tx *gorm.DB) error { return appendAuditEvent(tx, s, row) }); err != nil {
			t.Fatal(err)
		}
	}
	return storedAudit(t, s)
}

func storedAudit(t *testing.T, s *Store) []AuditEvent {
	t.Helper()
	var rows []AuditEvent
	if err := s.DB().Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// ensureTestTenant makes tenant id exist (only the default tenant does in a
// new database).
func ensureTestTenant(t *testing.T, s *Store, id TenantID) {
	t.Helper()
	if err := s.DB().Exec(`INSERT INTO tenants (id, slug, name, created_at) SELECT ?, ?, ?, CURRENT_TIMESTAMP WHERE NOT EXISTS (SELECT 1 FROM tenants WHERE id = ?)`,
		id, fmt.Sprintf("t%d", id), fmt.Sprintf("Tenant %d", id), id).Error; err != nil {
		t.Fatal(err)
	}
}

func verifyAll(t *testing.T, s *Store) AuditChainCheck {
	t.Helper()
	got, err := s.VerifyAuditChain(context.Background(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// Appends make one chain across tenants: ids 1, 2, 3, ... in order, the
// first linked to 32 zero bytes, each later one to the row before, whatever
// tenant either is in; and the whole chain verifies.
func TestAuditAppendsMakeOneChain(t *testing.T) {
	s := newTestStore(t)
	rows := appendTestAudit(t, s, 5)
	for i, r := range rows {
		if r.ID != uint64(i+1) || r.HashVersion != 1 {
			t.Fatalf("row %d: id %d version %d", i, r.ID, r.HashVersion)
		}
		prev := auditZeroHash
		if i > 0 {
			prev = rows[i-1].Hash
		}
		if !bytes.Equal(r.PrevHash, prev) {
			t.Fatalf("row %d links to %x, want %x", r.ID, r.PrevHash, prev)
		}
	}
	got := verifyAll(t, s)
	if got.Broken != nil || got.Checked != 5 || !got.Done || got.Last.ID != 5 || !bytes.Equal(got.Last.Hash, rows[4].Hash) || got.Start.ID != 1 {
		t.Fatalf("verify = %+v", got)
	}
	if got.OldestAt == nil || got.OldestAt.UnixMilli() != 1_000 || got.LatestAnchorAt != nil {
		t.Fatalf("oldest %v anchor %v", got.OldestAt, got.LatestAnchorAt)
	}
}

// An empty table verifies, with nothing checked.
func TestAuditVerifyOfAnEmptyChain(t *testing.T) {
	got := verifyAll(t, newTestStore(t))
	if got.Broken != nil || got.Checked != 0 || !got.Done || got.Last != nil {
		t.Fatalf("verify = %+v", got)
	}
}

// Changing, deleting or swapping a middle row is found at that row, with
// AUDIT_CHAIN_BROKEN naming its id; so is changing a row and its own hash
// (the next row no longer links).
func TestAuditVerifyFindsTamperingAtTheRow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tamper func(db *gorm.DB, rows []AuditEvent) error
		want   uint64
	}{
		// checked before the break is every remaining row below want.
		{"content changed", func(db *gorm.DB, _ []AuditEvent) error {
			return db.Exec(`UPDATE audit_events SET actor_name = 'mallory' WHERE id = 3`).Error
		}, 3},
		{"content and its hash changed", func(db *gorm.DB, rows []AuditEvent) error {
			r := rows[2]
			r.ObjectID = strp("99")
			sum, _ := auditLinkHash(r.PrevHash, &r)
			return db.Exec(`UPDATE audit_events SET object_id = '99', hash = ? WHERE id = 3`, sum).Error
		}, 4},
		{"row deleted", func(db *gorm.DB, _ []AuditEvent) error {
			return db.Exec(`DELETE FROM audit_events WHERE id = 3`).Error
		}, 4},
		{"rows swapped", func(db *gorm.DB, _ []AuditEvent) error {
			return db.Transaction(func(tx *gorm.DB) error {
				for _, stmt := range []string{`UPDATE audit_events SET id = 100 WHERE id = 3`, `UPDATE audit_events SET id = 3 WHERE id = 4`, `UPDATE audit_events SET id = 4 WHERE id = 100`} {
					if err := tx.Exec(stmt).Error; err != nil {
						return err
					}
				}
				return nil
			})
		}, 3},
		{"first row's link changed", func(db *gorm.DB, _ []AuditEvent) error {
			return db.Exec(`UPDATE audit_events SET prev_hash = ? WHERE id = 1`, bytes.Repeat([]byte{1}, 32)).Error
		}, 1},
		{"version changed", func(db *gorm.DB, _ []AuditEvent) error {
			return db.Exec(`UPDATE audit_events SET hash_version = 2 WHERE id = 2`).Error
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			rows := appendTestAudit(t, s, 6)
			if err := tc.tamper(s.DB(), rows); err != nil {
				t.Fatal(err)
			}
			got := verifyAll(t, s)
			if got.Broken == nil || got.BrokenID != tc.want || got.Broken.Code() != messages.ErrorAuditChainBroken || got.Broken.Params()["id"] != tc.want {
				t.Fatalf("verify = %+v (broken %v), want broken at %d", got, got.Broken, tc.want)
			}
			var below int64
			if err := s.DB().Model(&AuditEvent{}).Where("id < ?", tc.want).Count(&below).Error; err != nil {
				t.Fatal(err)
			}
			if got.Checked != below {
				t.Fatalf("checked %d before the break, want %d", got.Checked, below)
			}
		})
	}
}

// A rolled back transaction leaves nothing on the chain: the next append
// takes the id and links to the head the rollback left.
func TestAuditRolledBackAppendLeavesNoLink(t *testing.T) {
	s := newTestStore(t)
	rows := appendTestAudit(t, s, 2)
	boom := errors.New("injected after the append")
	err := s.db.Transaction(func(tx *gorm.DB) error {
		row := &AuditEvent{TenantID: 1, At: 5, ActorKind: AuditActorSystem, ActorName: AuditSourceSeed, Action: "nodes.update", Result: AuditResultOK}
		if err := appendAuditEvent(tx, s, row); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	after := appendTestAudit(t, s, 1)
	if len(after) != 3 || after[2].ID != 3 || !bytes.Equal(after[2].PrevHash, rows[1].Hash) {
		t.Fatalf("after a rollback the chain is %+v", after)
	}
	if got := verifyAll(t, s); got.Broken != nil || got.Checked != 3 {
		t.Fatalf("verify = %+v", got)
	}
}

// Several appends in one transaction (as a batch of refusals writes them)
// each read the head the previous one left, and join the same chain as the
// appends around them.
func TestAuditAppendsInOneTransactionJoinTheChain(t *testing.T) {
	s := newTestStore(t)
	appendTestAudit(t, s, 2)
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		for i := 0; i < 3; i++ {
			row := &AuditEvent{TenantID: 1, At: int64(10 + i), ActorKind: AuditActorSession, ActorName: "alice", Action: "nodes.delete",
				Result: AuditResultRefused, Code: strp("ACTION_NOT_ALLOWED")}
			if err := appendAuditEvent(tx, s, row); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	appendTestAudit(t, s, 1)
	if got := verifyAll(t, s); got.Broken != nil || got.Checked != 6 || got.Last.ID != 6 {
		t.Fatalf("verify = %+v", got)
	}
}

// A batch joins the chain in order, links each row to the one before and
// verifies, whether its rows are of one tenant or of several.
//
//	go test -tags tenantguard ./internal/server/store -run TestAuditBatchAppendJoinsTheChain
func TestAuditBatchAppendJoinsTheChain(t *testing.T) {
	s := newTestStore(t)
	appendTestAudit(t, s, 2)
	batch := func(tenants ...TenantID) []*AuditEvent {
		rows := make([]*AuditEvent, len(tenants))
		for i, tenant := range tenants {
			rows[i] = &AuditEvent{TenantID: tenant, At: int64(20 + i), ActorKind: AuditActorSession, ActorName: "alice", Action: "models.delete", Result: AuditResultOK}
		}
		return rows
	}
	if err := s.db.Transaction(func(tx *gorm.DB) error { return appendAuditEvents(tx, s, batch(1, 1, 1)) }); err != nil {
		t.Fatal(err)
	}
	rows := storedAudit(t, s)
	if len(rows) != 5 || rows[2].ID != 3 || !bytes.Equal(rows[2].PrevHash, rows[1].Hash) || !bytes.Equal(rows[4].PrevHash, rows[3].Hash) {
		t.Fatalf("rows = %+v", rows)
	}
	if got := verifyAll(t, s); got.Broken != nil || got.Checked != 5 {
		t.Fatalf("verify = %+v", got)
	}
	ensureTestTenant(t, s, 2)
	if err := s.db.Transaction(func(tx *gorm.DB) error { return appendAuditEvents(tx, s, batch(1, 2, 1)) }); err != nil {
		t.Fatal(err)
	}
	rows = storedAudit(t, s)
	if len(rows) != 8 || rows[5].TenantID != 1 || rows[6].TenantID != 2 || rows[7].TenantID != 1 {
		t.Fatalf("a mixed batch: rows = %+v", rows)
	}
	if got := verifyAll(t, s); got.Broken != nil || got.Checked != 8 {
		t.Fatalf("verify after a mixed batch = %+v", got)
	}
}

// A batch longer than one insert statement carries (auditInsertBatch) is
// inserted in several statements and still joins the chain whole, every
// row linked to the one before across the statements' boundary.
//
//	go test -tags tenantguard ./internal/server/store -run TestAuditBatchAppendPastOneInsert
func TestAuditBatchAppendPastOneInsert(t *testing.T) {
	s := newTestStore(t)
	appendTestAudit(t, s, 1)
	rows := make([]*AuditEvent, auditInsertBatch+1)
	for i := range rows {
		rows[i] = &AuditEvent{TenantID: DefaultTenantID, At: int64(20 + i), ActorKind: AuditActorSession, ActorName: "alice", Action: "models.delete", Result: AuditResultOK}
	}
	if err := s.db.Transaction(func(tx *gorm.DB) error { return appendAuditEvents(tx, s, rows) }); err != nil {
		t.Fatal(err)
	}
	stored := storedAudit(t, s)
	if len(stored) != auditInsertBatch+2 {
		t.Fatalf("%d rows, want %d", len(stored), auditInsertBatch+2)
	}
	for i := 1; i < len(stored); i++ {
		if stored[i].ID != stored[i-1].ID+1 || !bytes.Equal(stored[i].PrevHash, stored[i-1].Hash) {
			t.Fatalf("row %d (id %d) does not follow row %d", i, stored[i].ID, i-1)
		}
	}
	if got := verifyAll(t, s); got.Broken != nil || got.Checked != int64(auditInsertBatch+2) {
		t.Fatalf("verify = %+v", got)
	}
}

// A verification in parts continues after the cursor it returned and
// reaches the same head as one call.
func TestAuditVerifyContinuesAfterItsCursor(t *testing.T) {
	s := newTestStore(t)
	rows := appendTestAudit(t, s, 7)
	var cursor *AuditChainLink
	var total int64
	for i := 0; ; i++ {
		got, err := s.VerifyAuditChain(context.Background(), cursor, 3)
		if err != nil || got.Broken != nil {
			t.Fatalf("part %d: %+v %v", i, got, err)
		}
		total += got.Checked
		cursor = got.Last
		if got.Done {
			break
		}
		if i > 5 {
			t.Fatal("verification never finished")
		}
	}
	if total != 7 || cursor.ID != 7 || !bytes.Equal(cursor.Hash, rows[6].Hash) {
		t.Fatalf("checked %d, head %+v", total, cursor)
	}
	// A cursor whose hash is not the row's is found at the next row.
	forged := &AuditChainLink{ID: 3, Hash: bytes.Repeat([]byte{9}, 32)}
	got, err := s.VerifyAuditChain(context.Background(), forged, 0)
	if err != nil || got.BrokenID != 4 {
		t.Fatalf("forged cursor: %+v %v", got, err)
	}
}

// appendAuditEvent refuses a row without its tenant, action, actor or
// result, a refusal without its code, an ok with one, and an anchor hash on
// anything but a trim's anchor; the transaction fails, so the write it
// records does not commit.
func TestAuditAppendRefusesAnIncompleteRow(t *testing.T) {
	s := newTestStore(t)
	ok := func() *AuditEvent {
		return &AuditEvent{TenantID: 1, At: 1, ActorKind: AuditActorSession, ActorName: "alice", Action: "nodes.delete", Result: AuditResultOK}
	}
	for name, change := range map[string]func(*AuditEvent){
		"no tenant":            func(r *AuditEvent) { r.TenantID = 0 },
		"no action":            func(r *AuditEvent) { r.Action = "" },
		"no actor":             func(r *AuditEvent) { r.ActorName = "" },
		"unknown actor kind":   func(r *AuditEvent) { r.ActorKind = "robot" },
		"unknown result":       func(r *AuditEvent) { r.Result = "maybe" },
		"refused without code": func(r *AuditEvent) { r.Result = AuditResultRefused },
		"ok with a code":       func(r *AuditEvent) { r.Code = strp("X") },
		"anchor hash":          func(r *AuditEvent) { r.AnchorHash = auditZeroHash },
	} {
		row := ok()
		change(row)
		err := s.db.Transaction(func(tx *gorm.DB) error { return appendAuditEvent(tx, s, row) })
		if !errors.Is(err, errAuditRowInvalid) {
			t.Errorf("%s: err = %v, want errAuditRowInvalid", name, err)
		}
	}
	if n := len(storedAudit(t, s)); n != 0 {
		t.Fatalf("%d rows written", n)
	}
}

// A text over its limit is cut, at a rune boundary, before it is hashed, so
// the stored row verifies.
func TestAuditAppendCutsLongTextBeforeHashing(t *testing.T) {
	s := newTestStore(t)
	row := &AuditEvent{TenantID: 1, At: 1, ActorKind: AuditActorSession, ActorName: strings.Repeat("é", 40), Action: "nodes.delete",
		ObjectName: strp(strings.Repeat("x", 300)), Result: AuditResultOK}
	if err := s.db.Transaction(func(tx *gorm.DB) error { return appendAuditEvent(tx, s, row) }); err != nil {
		t.Fatal(err)
	}
	got := storedAudit(t, s)[0]
	if len(got.ActorName) != 64 || len(*got.ObjectName) != 255 {
		t.Fatalf("stored name %d bytes, object name %d", len(got.ActorName), len(*got.ObjectName))
	}
	if v := verifyAll(t, s); v.Broken != nil {
		t.Fatalf("verify = %+v", v)
	}
}

// The chain head read, the verification's page and the anchor lookups use
// the primary key or an index, with no sort and no full scan (ADR 0104
// decisions 8 and 10).
func TestAuditChainQueryPlans(t *testing.T) {
	s := newTestStore(t)
	appendTestAudit(t, s, 3)
	for _, tc := range []struct {
		name, query string
		args        []any
		want        string
	}{
		{"chain head", `SELECT id, hash FROM audit_events ORDER BY id DESC LIMIT 1`, nil, "SCAN audit_events"},
		{"verification page", `SELECT * FROM audit_events WHERE id > ? ORDER BY id ASC LIMIT 500`, []any{0}, "SEARCH audit_events USING INTEGER PRIMARY KEY"},
		{"anchor before the oldest row", `SELECT * FROM audit_events WHERE tenant_id = ? AND object_kind = ? AND object_id = ? AND action = ? ORDER BY at DESC LIMIT 1`,
			[]any{1, AuditObjectAuditEvent, "7", auditTrimAction}, "idx_audit_events_tenant_object_at"},
		{"latest anchor", `SELECT at FROM audit_events WHERE tenant_id = ? AND action = ? ORDER BY at DESC LIMIT 1`, []any{1, auditTrimAction}, "idx_audit_events_tenant_action_at"},
	} {
		plan := queryPlan(t, s.DB(), tc.query, tc.args)
		t.Logf("%s: %s", tc.name, plan)
		if !strings.Contains(plan, tc.want) || strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%s: plan %q, want %q and no sort", tc.name, plan, tc.want)
		}
		if tc.want != "SCAN audit_events" && strings.Contains(plan, "SCAN audit_events") {
			t.Errorf("%s: plan %q scans the table", tc.name, plan)
		}
	}
}

// testAudit is the Audit store tests write with: an administrator's session
// in the default tenant.
var testAudit = Audit{Tenant: DefaultTenantID, ActorKind: AuditActorSession, ActorUserID: 1, ActorName: "admin", Action: "users.manage", RequestID: "rtest-1"}

// A request's mark counts an event only once its transaction committed: a
// rolled back write leaves the mark empty, and a later committed one counts.
func TestAuditMarkCountsCommittedEvents(t *testing.T) {
	s := newTestStore(t)
	u := &User{TenantID: DefaultTenantID, Username: "carol", Role: "user"}
	if err := s.DB().Create(u).Error; err != nil {
		t.Fatal(err)
	}
	a := testAudit
	a.Mark = NewAuditMark()
	if _, err := s.InTenant(DefaultTenantID).LockUser(a, u.ID, "wrong", nil); err == nil {
		t.Fatal("an invalid lock was accepted")
	}
	boom := errors.New("injected")
	if err := s.settleAudit(a, s.db.Transaction(func(tx *gorm.DB) error {
		if err := s.recordAudit(tx, a, userAuditObject(u)); err != nil {
			return err
		}
		return boom
	})); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if a.Mark.Committed() != 0 || len(storedAudit(t, s)) != 0 {
		t.Fatalf("a rolled back write counts %d events, %d stored", a.Mark.Committed(), len(storedAudit(t, s)))
	}
	if _, err := s.InTenant(DefaultTenantID).LockUser(a, u.ID, LockReasonAdmin, nil); err != nil {
		t.Fatal(err)
	}
	if a.Mark.Committed() != 1 {
		t.Fatalf("a committed write counts %d events", a.Mark.Committed())
	}
	ev := storedAudit(t, s)[0]
	if deref(ev.ObjectKind) != AuditObjectUser || deref(ev.ObjectID) != AuditObjectID(u.ID) || deref(ev.ObjectName) != "carol" || ev.TenantID != DefaultTenantID {
		t.Fatalf("event %+v", ev)
	}
}

// An account of another tenant records its events in its own tenant.
func TestAuditEventOfAnAccountIsInItsTenant(t *testing.T) {
	s := newTestStore(t)
	ensureTestTenant(t, s, 2)
	u := &User{TenantID: 2, Username: "dave", Role: "user"}
	if err := s.DB().Create(u).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.InTenant(2).DisableUser(testAudit, u.ID); err != nil {
		t.Fatal(err)
	}
	if ev := storedAudit(t, s)[0]; ev.TenantID != 2 {
		t.Fatalf("event in tenant %d, want 2", ev.TenantID)
	}
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
