package store

import (
	"context"
	"errors"
	"testing"
	"time"
	"unicode/utf8"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

func refusal(name, client string) Audit {
	return Audit{Tenant: DefaultTenantID, ActorKind: AuditActorSession, ActorUserID: 9, ActorName: name, Action: "nodes.delete", ClientAddr: client}
}

// A refusal queued by a request is appended by the next batch, on the same
// chain as the writes around it, keeping the time it was queued.
func TestAuditQueueAppendsRefusalsToTheChain(t *testing.T) {
	s := newTestStore(t)
	appendTestAudit(t, s, 2)
	before := time.Now().UTC().UnixMilli()
	s.QueueAudit(refusal("alice", "203.0.113.1"), AuditObject{ID: "n1"}, AuditResultRefused, "ACTION_NOT_ALLOWED")
	s.QueueAudit(refusal("alice", "203.0.113.1"), AuditObject{}, AuditResultFailed, "INTERNAL_ERROR")
	if n := len(storedAudit(t, s)); n != 2 {
		t.Fatalf("%d rows before the batch, want 2: queueing writes nothing", n)
	}
	s.FlushAuditQueue(context.Background())
	appendTestAudit(t, s, 1)
	rows := storedAudit(t, s)
	if len(rows) != 5 || rows[2].Result != AuditResultRefused || deref(rows[2].Code) != "ACTION_NOT_ALLOWED" || deref(rows[2].ObjectID) != "n1" ||
		rows[3].Result != AuditResultFailed || rows[2].At < before {
		t.Fatalf("rows %+v", rows)
	}
	if v := verifyAll(t, s); v.Broken != nil || v.Checked != 5 {
		t.Fatalf("verify = %+v", v)
	}
}

// One actor over its rate is dropped and counted, without holding back
// another actor; an incomplete event is not queued at all.
func TestAuditQueueLimitsEachActor(t *testing.T) {
	s := newTestStore(t)
	for i := 0; i < int(auditActorBurst)+30; i++ {
		s.QueueAudit(refusal("script", "198.51.100.7"), AuditObject{}, AuditResultRefused, "ACTION_NOT_ALLOWED")
	}
	s.QueueAudit(refusal("alice", "203.0.113.1"), AuditObject{}, AuditResultRefused, "ACTION_NOT_ALLOWED")
	s.QueueAudit(Audit{Tenant: DefaultTenantID, ActorKind: AuditActorSession, ActorName: "x"}, AuditObject{}, AuditResultRefused, "X")
	s.FlushAuditQueue(context.Background())
	rows := storedAudit(t, s)
	if len(rows) != int(auditActorBurst)+1 || rows[len(rows)-1].ActorName != "alice" {
		t.Fatalf("%d rows appended, want the burst of one actor and the other's", len(rows))
	}
	if got := s.AuditDropped(); got[AuditDropRateLimited] < 29 || got[AuditDropQueueFull] != 0 {
		t.Fatalf("dropped = %v", got)
	}
}

// A full queue drops what does not fit and counts it.
func TestAuditQueueDropsWhenFull(t *testing.T) {
	s := newTestStore(t)
	for i := 0; i < auditQueueCapacity+5; i++ {
		s.QueueAudit(refusal("u", string(rune('a'+i%26))+time.Duration(i).String()), AuditObject{}, AuditResultRefused, "X_CODE")
	}
	if got := s.AuditDropped()[AuditDropQueueFull]; got != 5 {
		t.Fatalf("queue_full = %d, want 5", got)
	}
	s.FlushAuditQueue(context.Background())
	if n := len(storedAudit(t, s)); n != auditQueueCapacity {
		t.Fatalf("%d appended, want %d in batches of %d", n, auditQueueCapacity, auditQueueBatch)
	}
	if v := verifyAll(t, s); v.Broken != nil {
		t.Fatalf("verify = %+v", v)
	}
}

// A batch the database refuses is dropped and counted, and the queue goes on.
func TestAuditQueueCountsAFailedBatch(t *testing.T) {
	s := newTestStore(t)
	s.QueueAudit(refusal("alice", "203.0.113.1"), AuditObject{}, AuditResultRefused, "ACTION_NOT_ALLOWED")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.FlushAuditQueue(ctx)
	if got := s.AuditDropped()[AuditDropWriteFailed]; got != 1 {
		t.Fatalf("write_failed = %d, want 1", got)
	}
	if n := len(storedAudit(t, s)); n != 0 {
		t.Fatalf("%d rows written", n)
	}
}

// The loop appends what is queued within about a second, reports the drop
// counts, and on stop writes the last batch.
func TestRunAuditQueueAppendsAndStops(t *testing.T) {
	s := newTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	reported := make(chan map[string]uint64, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunAuditQueue(ctx, func(m map[string]uint64) { reported <- m })
	}()
	s.QueueAudit(refusal("alice", "203.0.113.1"), AuditObject{}, AuditResultRefused, "ACTION_NOT_ALLOWED")
	select {
	case <-reported:
	case <-time.After(10 * time.Second):
		t.Fatal("the loop never appended the batch")
	}
	if n := len(storedAudit(t, s)); n != 1 {
		t.Fatalf("%d rows after a tick", n)
	}
	s.QueueAudit(refusal("bob", "203.0.113.2"), AuditObject{}, AuditResultRefused, "ACTION_NOT_ALLOWED")
	cancel()
	<-done
	if n := len(storedAudit(t, s)); n != 2 {
		t.Fatalf("%d rows after the stop, want the last batch written", n)
	}
	if v := verifyAll(t, s); v.Broken != nil {
		t.Fatalf("verify = %+v", v)
	}
}

// The system events of the closed sources: the first administrator is a
// seed event, `gpuworks reset-password` and a password set on the host are
// reset_password events, each on the account and with no request.
func TestAuditSystemEventsOfSeedAndPasswordReset(t *testing.T) {
	s := newTestStore(t)
	if _, _, _, err := s.EnsureAdmin("root", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecoverUserPassword("root", "another-password-2026!"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetUserPasswordFromHost("root", "third-password-2026!"); err != nil {
		t.Fatal(err)
	}
	rows := storedAudit(t, s)
	if len(rows) != 3 {
		t.Fatalf("%d events, want 3", len(rows))
	}
	for i, want := range []struct{ source, action string }{{AuditSourceSeed, "users.manage"}, {AuditSourceResetPassword, "auth.password"}, {AuditSourceResetPassword, "auth.password"}} {
		r := rows[i]
		if r.ActorKind != AuditActorSystem || r.ActorName != want.source || r.Action != want.action || r.ActorUserID != nil ||
			r.RequestID != nil || r.ClientAddr != nil || r.CredentialRef != nil || deref(r.ObjectName) != "root" || r.TenantID != DefaultTenantID {
			t.Fatalf("event %d = %+v", i, r)
		}
	}
}

// Text that is not UTF-8 is stored, and hashed, as valid UTF-8.
func TestAuditTextIsStoredAsValidUTF8(t *testing.T) {
	s := newTestStore(t)
	s.QueueAudit(refusal("alice", "203.0.113.1"), AuditObject{ID: "\xff\xfe"}, AuditResultRefused, "X_CODE")
	s.FlushAuditQueue(context.Background())
	rows := storedAudit(t, s)
	if len(rows) != 1 || !utf8.ValidString(deref(rows[0].ObjectID)) {
		t.Fatalf("stored %q", deref(rows[0].ObjectID))
	}
	if v := verifyAll(t, s); v.Broken != nil {
		t.Fatalf("verify %+v", v)
	}
}

// A key whose binding the store refuses is not created: no key, no event.
func TestAPIKeyWithARefusedBindingIsNotCreated(t *testing.T) {
	s := newTestStore(t)
	_, err := s.InTenant(DefaultTenantID).CreateScopedAPIKey(testAudit, "client", 7, APIKeyScope{}, &APIKeyPriority{Class: "no-such-class"})
	if !errors.Is(err, ErrPriorityClassInvalid) {
		t.Fatalf("err = %v", err)
	}
	var keys int64
	if err := tenantAPIKeys(s.DB(), DefaultTenantID).Count(&keys).Error; err != nil || keys != 0 {
		t.Fatalf("%d keys after a refused binding (%v)", keys, err)
	}
	if n := len(storedAudit(t, s)); n != 0 {
		t.Fatalf("%d events after a refused binding", n)
	}
}

// A credential's events (a platform token, an API key, a management
// session) are in the credential's own tenant, whoever acts on it: here a
// platform administrator of the default tenant acts on tenant 2's.
//
//	go test -tags tenantguard ./internal/server/store -run TestAuditEventsOfCredentialsAreInTheirOwnTenant
func TestAuditEventsOfCredentialsAreInTheirOwnTenant(t *testing.T) {
	s := newTestStore(t)
	ensureTestTenant(t, s, 2)
	dora := &User{TenantID: 2, Username: "dora", PasswordHash: "hash-of-dora", Role: "user"}
	if err := s.DB().Create(dora).Error; err != nil {
		t.Fatal(err)
	}
	platform := testAudit
	platform.Tenant = DefaultTenantID
	second := s.InTenant(2)
	_, token, err := second.CreatePlatformToken(platform, dora.ID, "ci", PlatformTokenRead, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.DeletePlatformToken(platform, dora.ID, token.ID); err != nil {
		t.Fatal(err)
	}
	key, err := second.CreateScopedAPIKey(platform, "client", dora.ID, APIKeyScope{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.RevokeAPIKey(platform, auth.PrefixOf(key)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateManagementSession(platform, dora, time.Hour, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	events := storedAudit(t, s)
	kinds := map[string]int{}
	for _, ev := range events {
		kinds[deref(ev.ObjectKind)]++
		if ev.TenantID != 2 {
			t.Fatalf("%s event in tenant %d, want 2", deref(ev.ObjectKind), ev.TenantID)
		}
	}
	if len(events) != 5 || kinds[AuditObjectPlatformToken] != 2 || kinds[AuditObjectAPIKey] != 2 || kinds[AuditObjectUser] != 1 {
		t.Fatalf("events by kind = %v, want 2 token, 2 key and the session's 1 on the account", kinds)
	}
	if v := verifyAll(t, s); v.Broken != nil {
		t.Fatalf("verify %+v", v)
	}
}

// Control characters, NUL included, are stored and hashed as U+FFFD: a
// replicated database stores a text up to its first NUL.
func TestAuditTextHasNoControlCharacters(t *testing.T) {
	s := newTestStore(t)
	s.QueueAudit(refusal("alice", "203.0.113.1"), AuditObject{ID: "a\x00b\x1bc\x7f"}, AuditResultRefused, "X_CODE")
	s.FlushAuditQueue(context.Background())
	rows := storedAudit(t, s)
	if got := deref(rows[0].ObjectID); got != "a\uFFFDb\uFFFDc\uFFFD" {
		t.Fatalf("stored %q", got)
	}
	if v := verifyAll(t, s); v.Broken != nil {
		t.Fatalf("verify %+v", v)
	}
}

// One actor's route-level ok events are bounded by a bucket of their own,
// ten times the refusals', so a loop of successes cannot fill the queue
// that holds everyone's refusals; an invalid event is counted.
func TestAuditQueueBoundsOneActorsSuccesses(t *testing.T) {
	s := newTestStore(t)
	for i := 0; i < int(auditActorBurst*auditOKFactor)+50; i++ {
		s.QueueAudit(refusal("script", "198.51.100.7"), AuditObject{}, AuditResultOK, "")
	}
	s.QueueAudit(refusal("alice", "203.0.113.1"), AuditObject{}, AuditResultRefused, "ACTION_NOT_ALLOWED")
	s.QueueAudit(Audit{Tenant: DefaultTenantID, ActorKind: AuditActorSession}, AuditObject{}, AuditResultRefused, "X")
	got := s.AuditDropped()
	if got[AuditDropRateLimited] < 50 || got[AuditDropInvalid] != 1 || got[AuditDropQueueFull] != 0 {
		t.Fatalf("dropped = %v", got)
	}
	s.FlushAuditQueue(context.Background())
	rows := storedAudit(t, s)
	if rows[len(rows)-1].ActorName != "alice" {
		t.Fatal("the other actor's refusal was not kept")
	}
}
