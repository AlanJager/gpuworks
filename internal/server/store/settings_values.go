package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// InvalidSettingError is the error for a setting whose value is not one JSON
// value of the type key holds (SETTING_JSON_INVALID, naming the setting).
// cause, when not nil, is why the value was refused.
func InvalidSettingError(key SettingKey, cause error) error {
	text := fmt.Sprintf("setting %q is not valid JSON", key)
	if cause != nil {
		text = fmt.Sprintf("setting %q holds no valid value: %v", key, cause)
	}
	return messages.WrapProductError(messages.ErrorSettingJSONInvalid, text, map[string]any{"setting": string(key)}, cause)
}

// IsInvalidSetting reports whether err is InvalidSettingError's.
func IsInvalidSetting(err error) bool {
	var productErr *messages.ProductError
	return errors.As(err, &productErr) && productErr.Code() == messages.ErrorSettingJSONInvalid
}

// CheckSettingValue says whether raw may be stored under key: it must be one
// JSON value, and a key the store reads must hold the type its reader
// decodes, checked by that same decoder so the write and the read cannot
// disagree. Keys with their own validation in the API (terminal, deployment,
// the community catalog) and keys with their own routes are checked there.
func CheckSettingValue(key SettingKey, raw string) error {
	if !json.Valid([]byte(raw)) {
		return InvalidSettingError(key, nil)
	}
	var err error
	switch key {
	case SettingOrphanCleanup:
		_, err = decodeOrphanCleanup(raw)
	case SettingOfficialCatalogs:
		_, err = decodeOfficialCatalogState(raw)
	case SettingUsageReportLastDay:
		_, err = decodeUsageReportLastDay(raw)
	case SettingMCPEnabled:
		err = decodeJSONBoolean(raw)
	case SettingStoragePolicy:
		_, err = decodeStoragePolicy(raw)
	case SettingControlPlane:
		_, err = decodeControlPlaneIdentity(raw)
	}
	if err != nil {
		return InvalidSettingError(key, err)
	}
	return nil
}

// decodeOrphanCleanup reads the orphan_cleanup switch: a JSON boolean.
func decodeOrphanCleanup(raw string) (bool, error) {
	var enabled bool
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &enabled); err != nil {
		return false, fmt.Errorf("orphan_cleanup must be a JSON boolean")
	}
	return enabled, nil
}

// decodeJSONBoolean accepts a JSON boolean, the type of mcp.enabled (its
// reader compares the stored text with "true").
func decodeJSONBoolean(raw string) error {
	var b bool
	if err := json.Unmarshal([]byte(raw), &b); err != nil {
		return fmt.Errorf("the value must be a JSON boolean")
	}
	return nil
}

// decodeUsageReportLastDay reads the last reported day: a JSON string.
func decodeUsageReportLastDay(raw string) (string, error) {
	var day string
	if err := json.Unmarshal([]byte(raw), &day); err != nil {
		return "", fmt.Errorf("usage_report_last_day must be a JSON string")
	}
	return day, nil
}
