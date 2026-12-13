package store

import (
	"errors"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// CreateManagementSession creates a revocable credential after verifying that
// the password snapshot used at login still matches the account in storage
// and that the account may hold a session now: ErrUserDisabled, or an
// AccountLockedError, when it may not. The sign-in's audit event (a's action,
// auth.sign_in for a sign-in) is appended in the same transaction, on the
// account, naming the session it opened (auth.SessionRef), so every later
// write of the session finds it (ADR 0104 decision 1).
func (s *Store) CreateManagementSession(a Audit, user *User, idleTTL, maxTTL time.Duration) (string, *ManagementSession, error) {
	if user == nil {
		return "", nil, ErrNotFound
	}
	if idleTTL <= 0 || maxTTL <= 0 {
		return "", nil, errors.New("session lifetimes must be positive")
	}
	raw := auth.NewToken(32)
	if raw == "" {
		return "", nil, errors.New("could not generate management session credential")
	}
	var session ManagementSession
	// The session is made in its account's tenant and records it, so its
	// later reads find the account there (ADR 0094 decision 4).
	t := s.InTenant(user.TenantID)
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var current User
		if err := t.users(t.mark(tx)).Where("id = ? AND password_hash = ?", user.ID, user.PasswordHash).First(&current).Error; err != nil {
			return sessionLookupError(err)
		}
		now := time.Now().UTC()
		// The tenant and the account as they are now: disabled or locked
		// since the sign-in checked them, they get no session (ADR 0100
		// decision 7).
		if err := tenantRefusalTx(tx, current.TenantID); err != nil {
			return err
		}
		if err := AccountRefusalWithLock(&current, AccountUseManagementSession, now); err != nil {
			return err
		}
		if err := sweepExpiredSessions(tx, now); err != nil {
			return err
		}
		session = ManagementSession{TokenHash: HashToken(raw), TenantID: current.TenantID, UserID: current.ID, CreatedAt: now, ExpiresAt: now.Add(idleTTL), AbsoluteExpiresAt: now.Add(maxTTL)}
		if session.ExpiresAt.After(session.AbsoluteExpiresAt) {
			session.ExpiresAt = session.AbsoluteExpiresAt
		}
		if err := t.mark(tx).Create(&session).Error; err != nil {
			return err
		}
		a.CredentialRef = auth.SessionRef(session.TokenHash)
		return s.recordAudit(tx, a, userAuditObject(&current))
	})
	if err := s.settleAudit(a, err); err != nil {
		return "", nil, err
	}
	return raw, &session, nil
}

// ManagementSessionByHash reads the account and session in one database
// snapshot. Roles and revocations are always read from authoritative storage.
//
// It runs on every authenticated management request, so it reads through the
// read pool: on the writer's single connection each request queued behind
// whatever status-update write was in flight (see Store.readDB). WAL readers
// see every committed revocation, so nothing is served stale.
func (s *Store) ManagementSessionByHash(hash string) (*User, *ManagementSession, error) {
	var user *User
	var session *ManagementSession
	err := s.reader().Transaction(func(tx *gorm.DB) error {
		var err error
		user, session, err = managementSessionByHash(tx, hash, time.Now().UTC())
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	// Disabling a tenant deletes its sessions in the same transaction; this
	// covers a session made in another process before that write reached it.
	if err := s.TenantRefusal(user.TenantID); err != nil {
		return nil, nil, err
	}
	return user, session, nil
}

func managementSessionByHash(db *gorm.DB, hash string, now time.Time) (*User, *ManagementSession, error) {
	session, err := sessionByHash(db, hash, now)
	if err != nil {
		return nil, nil, err
	}
	var user User
	if err := credentialAccounts(db, session.TenantID).First(&user, session.UserID).Error; err != nil {
		return nil, nil, sessionLookupError(err)
	}
	// Disabling and locking delete the sessions in the same transaction, so
	// this covers a session read in another process before that write
	// reached it, and a lock written outside the store.
	if err := AccountRefusal(&user, AccountUseManagementSession, now); err != nil {
		return nil, nil, err
	}
	return &user, session, nil
}

func sessionLookupError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound
	}
	return err
}

// RenewManagementSession extends an existing live session without exceeding
// its absolute deadline. A deleted or expired session can never be renewed.
func (s *Store) RenewManagementSession(hash string, idleTTL time.Duration) (*ManagementSession, error) {
	if idleTTL <= 0 {
		return nil, errors.New("session lifetime must be positive")
	}
	var session *ManagementSession
	err := s.db.Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		var err error
		_, session, err = managementSessionByHash(tx, hash, now)
		if err != nil {
			return err
		}
		session.ExpiresAt = now.Add(idleTTL)
		if session.ExpiresAt.After(session.AbsoluteExpiresAt) {
			session.ExpiresAt = session.AbsoluteExpiresAt
		}
		return tenantSessions(markTenant(tx, session.TenantID), session.TenantID).Where("token_hash = ?", hash).Update("expires_at", session.ExpiresAt).Error
	})
	if err != nil {
		return nil, err
	}
	return session, nil
}

// SignOut ends the session hash names with a's sign-out event (ADR 0104
// decision 4) in the same transaction: the actor is the session's account,
// the credential the session's reference. A session that is gone or expired,
// or whose account may no longer hold one, is deleted all the same and
// records nothing: no live session ended.
func (s *Store) SignOut(a Audit, hash string) error {
	err := s.db.Transaction(func(tx *gorm.DB) error {
		user, _, err := managementSessionByHash(tx, hash, time.Now().UTC())
		live := err == nil
		if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrUserDisabled) && !errors.Is(err, ErrAccountLocked) {
			return err
		}
		if err := deleteSessionByHash(tx, hash); err != nil || !live {
			return err
		}
		a.ActorKind, a.ActorUserID, a.ActorName, a.Tenant = AuditActorSession, user.ID, user.Username, user.TenantID
		a.CredentialRef = auth.SessionRef(hash)
		return s.recordAudit(tx, a, userAuditObject(user))
	})
	if err := s.settleAudit(a, err); err != nil {
		return err
	}
	s.publishManagementSession(hash, "deleted")
	return nil
}

// DeleteManagementSession revokes only the presented login, including when
// called again after its first successful deletion. It records nothing: the
// sign-in that could not finish uses it to take back the session it opened;
// a sign-out is SignOut.
func (s *Store) DeleteManagementSession(hash string) error {
	if err := deleteSessionByHash(s.db, hash); err != nil {
		return err
	}
	s.publishManagementSession(hash, "deleted")
	return nil
}

func (s *Store) publishManagementSession(key, reason string) {
	if s.Bus != nil {
		s.Bus.PublishChange("management-session", key, reason)
	}
}
