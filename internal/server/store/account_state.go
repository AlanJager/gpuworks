package store

import (
	"errors"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Account states (ADR 0100). An account is enabled, locked or disabled; this
// file is the one place that reads the columns holding the state
// (users.disabled_at, locked_at, locked_until, lock_reason) and decides what
// each state refuses. Every check site calls AccountRefusal, every
// projection (the user DTO, a connector's account list, the account an
// extension sees) calls AccountStateOf, and the writes that change the
// state live here too. The budget account_state_reads_outside_refusal
// counts reads anywhere else and stays at zero.
//
// Step 1 of ADR 0100 has no tenant states yet: the tenant's state joins the
// refusal when tenants can be disabled (step 2).

// AccountUse is what an account is used for at a check (decision 7).
type AccountUse uint8

const (
	// AccountUseSignIn: a password sign-in, a sign-in through an identity
	// connector, or the redemption of its ticket.
	AccountUseSignIn AccountUse = iota + 1
	// AccountUseManagementSession: creating or reading a management
	// session.
	AccountUseManagementSession
	// AccountUsePlatformToken: a request with one of the account's platform
	// tokens.
	AccountUsePlatformToken
	// AccountUseAPIKey: a request with one of the account's inference API
	// keys. A lock does not refuse it (decision 1).
	AccountUseAPIKey
)

// The reasons of a lock (decision 2), a closed set. admin is written only
// by the core's administration routes; an extension writes policy or
// security.
const (
	LockReasonAdmin    = "admin"
	LockReasonPolicy   = "policy"
	LockReasonSecurity = "security"
)

// ErrAccountLocked: the account is locked; sign-in, management sessions and
// platform tokens of the user are refused (ACCOUNT_LOCKED), its inference
// API keys are not.
var ErrAccountLocked = errors.New("account is locked")

// AccountLock is a lock in force: its reason, when it started and, when
// set, when it ends by itself.
type AccountLock struct {
	Reason string
	Since  time.Time
	Until  *time.Time
}

// AccountLockedError is ErrAccountLocked with the lock, for the refusals
// that tell the account's holder why: a sign-in after the password or the
// identity source confirmed the person, and a platform token's request.
// errors.Is(err, ErrAccountLocked) holds for it.
type AccountLockedError struct{ Lock AccountLock }

func (e *AccountLockedError) Error() string        { return ErrAccountLocked.Error() }
func (e *AccountLockedError) Is(target error) bool { return target == ErrAccountLocked }

// AccountRefusalError is the product error an account refusal (ADR 0100
// decision 1) is told to the account's holder with: USER_DISABLED for
// ErrUserDisabled, ACCOUNT_LOCKED with the lock's reason and end for an
// AccountLockedError. ok is false for any other error, a lock refusal
// without its lock included (a session read has nothing to tell). It is the
// one mapping of the refusals to codes, for the API and the extensions.
func AccountRefusalError(err error) (*messages.ProductError, bool) {
	var locked *AccountLockedError
	switch {
	case errors.Is(err, ErrUserDisabled):
		return messages.UserDisabled(), true
	case errors.As(err, &locked):
		return messages.AccountLocked(locked.Lock.Reason, locked.Lock.Until), true
	}
	return nil, false
}

// AccountState is the state an account is in now.
type AccountState string

const (
	AccountEnabled  AccountState = "enabled"
	AccountLocked   AccountState = "locked"
	AccountDisabled AccountState = "disabled"
)

// lockedAt reports whether u is locked at now: a lock whose locked_until is
// not after now has expired and reads as no lock (decision 2). Expiry is
// never written; the columns stay until the next lock or unlock.
func lockedAt(u *User, now time.Time) bool {
	return u.LockedAt != nil && u.LockReason != nil && (u.LockedUntil == nil || now.Before(*u.LockedUntil))
}

// AccountRefusal is the one decision of what an account's state refuses
// (decision 7): ErrUserDisabled for a disabled account, ErrAccountLocked for
// a locked one used for anything but an API key, nil otherwise. A disabled
// account that is also locked is refused as disabled. It reads only the row
// already in hand and allocates nothing.
func AccountRefusal(u *User, use AccountUse, now time.Time) error {
	if u.DisabledAt != nil {
		return ErrUserDisabled
	}
	if use != AccountUseAPIKey && lockedAt(u, now) {
		return ErrAccountLocked
	}
	return nil
}

// AccountRefusalWithLock is AccountRefusal with an AccountLockedError in
// place of ErrAccountLocked, for the refusals that name the lock to the
// account's holder.
func AccountRefusalWithLock(u *User, use AccountUse, now time.Time) error {
	err := AccountRefusal(u, use, now)
	if errors.Is(err, ErrAccountLocked) {
		return &AccountLockedError{Lock: AccountLock{Reason: *u.LockReason, Since: *u.LockedAt, Until: u.LockedUntil}}
	}
	return err
}

// AccountStateView is an account's state as the projections show it.
type AccountStateView struct {
	// State is disabled for a disabled account, locked or not; locked for a
	// lock in force; enabled otherwise.
	State AccountState
	// DisabledSince is when the account was disabled; nil when it is not.
	DisabledSince *time.Time
	// Lock is the lock in force, also on a disabled account; nil when there
	// is none, an expired one included.
	Lock *AccountLock
	// APIKeysUsable says whether the account's API keys can call the
	// gateway now, by AccountRefusal for AccountUseAPIKey.
	APIKeysUsable bool
}

// AccountStateOf is u's state at now.
func AccountStateOf(u *User, now time.Time) AccountStateView {
	v := AccountStateView{State: AccountEnabled, DisabledSince: u.DisabledAt, APIKeysUsable: AccountRefusal(u, AccountUseAPIKey, now) == nil}
	if lockedAt(u, now) {
		v.State = AccountLocked
		v.Lock = &AccountLock{Reason: *u.LockReason, Since: *u.LockedAt, Until: u.LockedUntil}
	}
	if u.DisabledAt != nil {
		v.State = AccountDisabled
	}
	return v
}

// accountStateColumns are the columns of users a check that reads only the
// state selects, with the id.
var accountStateColumns = []string{"id", "disabled_at", "locked_at", "locked_until", "lock_reason"}

// disableUserTx disables u, read in tx, and answers the sessions it deleted.
// An account already disabled is left as it is. Disabling the last local
// administrator who can sign in is ErrLastLocalAdmin (keepLocalAdminFloor).
func (t *TenantStore) disableUserTx(tx *gorm.DB, u *User) ([]ManagementSession, error) {
	if u.DisabledAt != nil {
		return nil, nil
	}
	now := time.Now().UTC()
	if err := t.keepLocalAdminFloor(tx, u, now); err != nil {
		return nil, err
	}
	if err := t.updateUserTx(tx, u, "disabled_at", now, now); err != nil {
		return nil, err
	}
	u.DisabledAt = &now
	var sessions []ManagementSession
	if err := tx.Where("user_id = ?", u.ID).Find(&sessions).Error; err != nil {
		return nil, err
	}
	return sessions, tx.Where("user_id = ?", u.ID).Delete(&ManagementSession{}).Error
}

// signInAdmins is db limited to the local administrators who can sign in at
// now: enabled, and not locked then (ADR 0100 decision 4). A lock with
// locked_until counts until that time, as lockedAt reads it.
func signInAdmins(db *gorm.DB, now time.Time) *gorm.DB {
	return db.Where("role = ? AND local_admin = ? AND disabled_at IS NULL AND (locked_at IS NULL OR (locked_until IS NOT NULL AND locked_until <= ?))",
		"admin", true, now)
}

// keepLocalAdminFloor refuses, with ErrLastLocalAdmin, a write that would
// take u out of the local administrators who can sign in at now when no
// other one is left: the floor of ADR 0071 decision 11, counted as ADR 0100
// decision 4 says, so disabling and locking are judged alike and locking
// one administrator and disabling the other cannot leave none. An account
// that cannot sign in now is not on the floor, and changing it changes
// nothing. The floor counts the whole installation; a local administrator
// can only be an account of the default tenant (ADR 0094 decision 3, held
// by a CHECK), so it is counted there.
func (t *TenantStore) keepLocalAdminFloor(tx *gorm.DB, u *User, now time.Time) error {
	if !u.IsLocalAdmin() || AccountRefusal(u, AccountUseSignIn, now) != nil {
		return nil //nolint:nilerr // An account that cannot sign in is not on the floor; the write is allowed.
	}
	var remaining int64
	admins := t.s.defaultTenant()
	if err := signInAdmins(admins.users(admins.mark(tx)), now).Where("id <> ?", u.ID).Count(&remaining).Error; err != nil {
		return err
	}
	if remaining == 0 {
		return ErrLastLocalAdmin
	}
	return nil
}

// enableUserTx enables u, read in tx; an enabled account is left as it is.
func (t *TenantStore) enableUserTx(tx *gorm.DB, u *User) error {
	if u.DisabledAt == nil {
		return nil
	}
	if err := t.updateUserTx(tx, u, "disabled_at", nil, time.Now().UTC()); err != nil {
		return err
	}
	u.DisabledAt = nil
	return nil
}
