package api

import (
	"errors"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

// OutboundPolicyManager is separate from the runtime permission reader: callers
// that supply read-only policies need not gain configuration-writing authority.
type OutboundPolicyManager interface {
	OutboundPolicy() (dto.ServerOutboundPolicy, error)
	UpdateOutboundPolicy(dto.ServerOutboundPolicyUpdate) (dto.ServerOutboundPolicy, error)
}

func (a *apiHandlers) getServerOutboundPolicy(w http.ResponseWriter, r *http.Request) {
	manager, ok := a.serverSettings().(OutboundPolicyManager)
	if !ok {
		writeJSON(w, http.StatusOK, dto.ServerOutboundPolicy{AllowPrivateHosts: []string{}})
		return
	}
	policy, err := manager.OutboundPolicy()
	if err != nil {
		writeOutboundPolicyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, policy)
}

func (a *apiHandlers) putServerOutboundPolicy(w http.ResponseWriter, r *http.Request) {
	var update dto.ServerOutboundPolicyUpdate
	invalid := func(w http.ResponseWriter, _ error) {
		writeProductError(w, http.StatusBadRequest, ErrorServerOutboundPolicyInvalid, "provide a restriction mode, a private-host list and the current revision", nil)
	}
	if !decodeJSONBodyAs(w, r, &update, jsonBody{Limit: 64 << 10, Invalid: invalid}) {
		return
	}
	if update.RestrictPrivateHosts == nil || update.AllowPrivateHosts == nil || update.Revision == "" {
		invalid(w, nil)
		return
	}
	manager, ok := a.serverSettings().(OutboundPolicyManager)
	if !ok {
		writeProductError(w, http.StatusConflict, ErrorServerOutboundPolicyReadOnly, "the server was started without an editable configuration file", nil)
		return
	}
	policy, err := manager.UpdateOutboundPolicy(update)
	if err != nil {
		writeOutboundPolicyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, policy)
}

func writeOutboundPolicyError(w http.ResponseWriter, err error) {
	var setting *ServerSettingsError
	if errors.As(err, &setting) {
		status := http.StatusBadRequest
		switch setting.Code {
		case ErrorServerOutboundPolicyConflict, ErrorServerOutboundPolicyReadOnly:
			status = http.StatusConflict
		case ErrorServerOutboundPolicyUnavailable:
			status = http.StatusServiceUnavailable
		}
		writeProductError(w, status, setting.Code, setting.Fallback, setting.Params)
		return
	}
	// YAML parser and filesystem errors may contain credentials or private paths.
	writeProductError(w, http.StatusServiceUnavailable, ErrorServerOutboundPolicyUnavailable, "the outbound policy configuration could not be read or saved", nil)
}
