package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/outbound"
)

func (a *apiHandlers) checkServerOutboundPolicy(w http.ResponseWriter, r *http.Request) {
	var request dto.ServerOutboundPolicyCheck
	invalid := func(w http.ResponseWriter, _ error) {
		writeProductError(w, http.StatusBadRequest, ErrorServerOutboundPolicyInvalid, "provide at most 32 exact source hosts", nil)
	}
	if !decodeJSONBodyAs(w, r, &request, jsonBody{Limit: 16 << 10, Invalid: invalid}) {
		return
	}
	if request.Hosts == nil || len(request.Hosts) > 32 {
		invalid(w, nil)
		return
	}
	hosts := make([]string, 0, len(request.Hosts))
	for _, raw := range request.Hosts {
		host, err := outbound.NormalizeHost(raw)
		if err != nil {
			writeProductError(w, http.StatusBadRequest, ErrorServerOutboundPolicyInvalid, "provide exact source hosts without URLs, ports, CIDRs or wildcards", nil)
			return
		}
		hosts = append(hosts, host)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	transport := a.outboundTransport()
	defer transport.CloseIdleConnections()
	results := make([]dto.ServerOutboundHostCheck, 0, len(hosts))
	for _, host := range hosts {
		status := "allowed"
		switch err := transport.CheckHost(ctx, host); {
		case errors.Is(err, outbound.ErrTargetNeedsAllow):
			status = "needs_allow"
		case errors.Is(err, outbound.ErrTargetDenied):
			status = "blocked"
		case err != nil:
			status = "unresolved"
		}
		results = append(results, dto.ServerOutboundHostCheck{Host: host, Status: status})
	}
	writeJSON(w, http.StatusOK, dto.NewList(results))
}
