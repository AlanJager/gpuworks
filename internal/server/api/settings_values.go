package api

import (
	"bytes"
	"encoding/json"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// checkedSettingBody is a PUT /settings/{key} body the store may keep: one
// JSON value of the type key holds (store.CheckSettingValue, the check its
// readers decode by), compacted so a reader comparing the stored text sees
// the value and not the client's whitespace. The error is
// SETTING_JSON_INVALID naming the setting.
func checkedSettingBody(key store.SettingKey, body []byte) ([]byte, error) {
	if err := store.CheckSettingValue(key, string(body)); err != nil {
		return nil, err
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, body); err != nil {
		return nil, store.InvalidSettingError(key, err)
	}
	return compact.Bytes(), nil
}

// settingValueJSON is how GET /settings lists one stored value: the value
// itself, or, when the store cannot read it, a dto.UnreadableSetting naming
// it, so one bad setting does not hide the others.
func settingValueJSON(key store.SettingKey, stored string) json.RawMessage {
	err := store.CheckSettingValue(key, stored)
	if err == nil {
		return json.RawMessage(stored)
	}
	marker := dto.UnreadableSetting{Error: dto.ProductMessage{
		Code:    messages.ErrorSettingJSONInvalid,
		Params:  map[string]any{"setting": key.String()},
		Message: err.Error(),
	}}
	raw, marshalErr := json.Marshal(marker)
	if marshalErr != nil {
		return json.RawMessage(`null`)
	}
	return raw
}
