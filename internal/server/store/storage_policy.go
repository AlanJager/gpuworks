package store

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
)

// StoragePolicy holds the platform-wide storage settings.
type StoragePolicy struct {
	// ReserveFreeBytes is the free space a node cache disk keeps; zero uses
	// the default (the smaller of 10% of the disk and 50 GiB).
	ReserveFreeBytes int64 `json:"reserve_free_bytes"`
}

// DefaultReserveFreeBytes is the reserve when the policy does not set one.
func DefaultReserveFreeBytes(diskTotal int64) int64 {
	const cap = 50 << 30
	tenth := diskTotal / 10
	if tenth > 0 && tenth < cap {
		return tenth
	}
	return cap
}

// StoragePolicy returns the current policy; a missing or corrupt value is the
// zero policy.
func (s *Store) StoragePolicy() StoragePolicy {
	var policy StoragePolicy
	if raw := s.GetSetting(SettingStoragePolicy); raw != "" {
		policy, _ = decodeStoragePolicy(raw)
	}
	return policy
}

// decodeStoragePolicy reads a storage_policy value; what it refuses reads as
// the zero policy.
func decodeStoragePolicy(raw string) (StoragePolicy, error) {
	var policy StoragePolicy
	if isJSONNull(raw) || json.Unmarshal([]byte(raw), &policy) != nil {
		return StoragePolicy{}, errors.New("storage_policy must be a JSON object whose reserve_free_bytes is a whole number of bytes")
	}
	if policy.ReserveFreeBytes < 0 {
		return StoragePolicy{}, errors.New("reserve_free_bytes must be non-negative")
	}
	return policy, nil
}

// SetStoragePolicy replaces the policy.
func (s *Store) SetStoragePolicy(policy StoragePolicy) error {
	if policy.ReserveFreeBytes < 0 {
		return errors.New("reserve_free_bytes must be non-negative")
	}
	b, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	return s.SetSetting(SettingStoragePolicy, string(b))
}

// StorageSettingsChange is what one request changes of the storage
// settings: this installation's name on shared storages and the free space
// every storage keeps; a nil field is left as it is.
type StorageSettingsChange struct {
	ControlPlaneName *string
	ReserveFreeBytes *int64
}

// ErrControlPlaneNameInvalid refuses a name outside 1-64 characters.
var ErrControlPlaneNameInvalid = errors.New("control plane name must be 1-64 characters")

// ErrReserveFreeBytesNegative refuses a negative free space to keep.
var ErrReserveFreeBytesNegative = errors.New("reserve_free_bytes must be non-negative")

// SetStorageSettings writes the settings change names in one transaction,
// with a's event on each setting it writes (control_plane, storage_policy),
// so a request that names both commits both or neither. It returns the
// identity as stored. A refused field writes nothing.
func (s *Store) SetStorageSettings(a Audit, change StorageSettingsChange) (ControlPlaneIdentity, error) {
	controlPlaneMu.Lock()
	defer controlPlaneMu.Unlock()
	identity, err := s.ensureControlPlaneIdentityLocked()
	if err != nil {
		return identity, err
	}
	writes := map[SettingKey]string{}
	if change.ControlPlaneName != nil {
		name := strings.TrimSpace(*change.ControlPlaneName)
		if name == "" || len(name) > 64 {
			return identity, ErrControlPlaneNameInvalid
		}
		identity.Name = name
		b, err := json.Marshal(identity)
		if err != nil {
			return identity, err
		}
		writes[SettingControlPlane] = string(b)
	}
	if change.ReserveFreeBytes != nil {
		policy := s.StoragePolicy()
		policy.ReserveFreeBytes = *change.ReserveFreeBytes
		if policy.ReserveFreeBytes < 0 {
			return identity, ErrReserveFreeBytesNegative
		}
		b, err := json.Marshal(policy)
		if err != nil {
			return identity, err
		}
		writes[SettingStoragePolicy] = string(b)
	}
	if len(writes) == 0 {
		a.NoteUnchanged()
		return identity, nil
	}
	keys := make([]SettingKey, 0, len(writes))
	for _, key := range []SettingKey{SettingControlPlane, SettingStoragePolicy} {
		if _, ok := writes[key]; ok {
			keys = append(keys, key)
		}
	}
	err = s.settleAudit(a, s.db.Transaction(func(tx *gorm.DB) error {
		for _, key := range keys {
			if err := tx.Save(&Setting{Key: string(key), Value: writes[key], UpdatedAt: time.Now().UTC()}).Error; err != nil {
				return err
			}
			if err := s.recordAudit(tx, a, settingAuditObject(key)); err != nil {
				return err
			}
		}
		return nil
	}))
	if err != nil {
		return identity, err
	}
	for _, key := range keys {
		s.Bus.PublishChange("setting", string(key), "updated")
	}
	return identity, nil
}
