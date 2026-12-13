package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The read side of the audit events (ADR 0104 decisions 7 and 10): the list,
// the export and the chain's verification. A platform administrator reads
// every tenant's events (or one tenant's with tenant_id) and may filter by
// client address and credential; anyone else with audit.read reads the
// events of their own tenant, without the socket peer and without the chain.

// auditEventRoutes mounts the list, the export and the verification.
func (a *apiHandlers) auditEventRoutes(r chi.Router) {
	r.Get("/audit-events", a.listAuditEvents)
	r.Get("/audit-events/export", a.exportAuditEvents)
	r.Post("/audit-events/verify", a.verifyAuditChain)
}

// auditFieldInvalid answers a parameter the read does not take.
func auditFieldInvalid(w http.ResponseWriter, field, detail string) {
	writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, field+": "+detail, map[string]any{"field": field, "detail": detail})
}

// auditCaller is who reads: a platform administrator or not, and the
// caller's tenant.
func (a *apiHandlers) auditCaller(r *http.Request) (platform bool, tenant store.TenantID) {
	claims, _ := a.claimsFromRequest(r)
	tenant = store.TenantID(claims.TenantID)
	if tenant == 0 {
		tenant = store.DefaultTenantID
	}
	return claims.PlatformAdministrator(), tenant
}

// listAuditEvents answers GET /api/v1/audit-events.
func (a *apiHandlers) listAuditEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	platform, tenant := a.auditCaller(r)
	f, ok := auditFilterOf(w, q)
	if !ok {
		return
	}
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > store.AuditPageMax {
			auditFieldInvalid(w, "limit", "must be 1 to "+strconv.Itoa(store.AuditPageMax))
			return
		}
		limit = n
	}
	var (
		page store.AuditPage
		err  error
	)
	if platform {
		var only store.TenantID
		if v := q.Get("tenant_id"); v != "" {
			n, perr := strconv.ParseUint(v, 10, 32)
			if perr != nil || n == 0 {
				auditFieldInvalid(w, "tenant_id", "must be a tenant id")
				return
			}
			only = store.TenantID(n)
		}
		page, err = a.d.Store.AuditEventsAcrossTenants(r.Context(), only, f, q.Get("cursor"), limit)
	} else {
		for _, field := range []string{"tenant_id", "client_addr", "credential_ref"} {
			if q.Has(field) {
				auditFieldInvalid(w, field, "only a platform administrator filters by it")
				return
			}
		}
		page, err = a.d.Store.InTenant(tenant).AuditEvents(r.Context(), f, q.Get("cursor"), limit)
	}
	switch {
	case errors.Is(err, store.ErrAuditCursorInvalid):
		auditFieldInvalid(w, "cursor", "not a cursor of this read")
		return
	case errors.Is(err, store.ErrAuditFilterNeedsTenant):
		auditFieldInvalid(w, "tenant_id", "required to filter by action or object across tenants")
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	var next *string
	if page.Next != "" {
		next = &page.Next
	}
	if platform {
		out := dto.PlatformAuditEventList{Items: make([]dto.PlatformAuditEvent, 0, len(page.Events)), Next: next}
		for _, ev := range page.Events {
			out.Items = append(out.Items, platformAuditEventDTO(ev))
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	records, err := a.d.Store.InTenant(tenant).AuditRecordsAsTenant(r.Context(), page.Events)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := dto.AuditEventList{Items: make([]dto.AuditEvent, 0, len(records)), Next: next}
	for _, rec := range records {
		out.Items = append(out.Items, auditEventDTO(rec))
	}
	writeJSON(w, http.StatusOK, out)
}

// auditFilterOf reads the filters every caller may use.
func auditFilterOf(w http.ResponseWriter, q map[string][]string) (store.AuditFilter, bool) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	var f store.AuditFilter
	for _, b := range []struct {
		name string
		dst  *int64
	}{{"from", &f.FromMS}, {"to", &f.ToMS}} {
		if v := get(b.name); v != "" {
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				auditFieldInvalid(w, b.name, "must be an RFC 3339 time")
				return f, false
			}
			*b.dst = t.UTC().UnixMilli()
		}
	}
	if f.FromMS != 0 && f.ToMS != 0 && f.ToMS <= f.FromMS {
		auditFieldInvalid(w, "to", "must be after from")
		return f, false
	}
	if v := get("actor_user_id"); v != "" {
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil || n == 0 {
			auditFieldInvalid(w, "actor_user_id", "must be a user id")
			return f, false
		}
		f.ActorUserID = uint(n)
	}
	switch r := get("result"); r {
	case "", store.AuditResultOK, store.AuditResultRefused, store.AuditResultFailed:
		f.Result = r
	default:
		auditFieldInvalid(w, "result", "must be ok, refused or failed")
		return f, false
	}
	f.Action, f.ObjectKind, f.ObjectID = get("action"), get("object_kind"), get("object_id")
	if f.ObjectID != "" && f.ObjectKind == "" {
		auditFieldInvalid(w, "object_kind", "required with object_id")
		return f, false
	}
	f.ClientAddr, f.CredentialRef = get("client_addr"), get("credential_ref")
	return f, true
}

// auditEventDTO is rec as a read answers it: a tenant's read hands in the
// record as the tenant sees it (store.TenantStore.AuditRecordsAsTenant), a
// platform administrator's the event whole.
func auditEventDTO(rec store.AuditRecord) dto.AuditEvent {
	return dto.AuditEvent{
		At:        rec.At.UTC().Format(time.RFC3339Nano),
		ActorKind: rec.ActorKind, ActorUserID: rec.ActorUserID, ActorName: rec.ActorName,
		ActorPlatformAdministrator: rec.ActorPlatformAdministrator, OnBehalfOf: rec.OnBehalfOf,
		Action: rec.Action, ObjectKind: rec.ObjectKind, ObjectID: rec.ObjectID, ObjectName: rec.ObjectName,
		Result: rec.Result, Code: rec.Code, RequestID: rec.RequestID, ClientAddr: rec.ClientAddr, CredentialRef: rec.CredentialRef,
	}
}

// platformAuditEventDTO is ev as a platform administrator's read answers it:
// every column but the chain's.
func platformAuditEventDTO(ev store.AuditEvent) dto.PlatformAuditEvent {
	return dto.PlatformAuditEvent{AuditEvent: auditEventDTO(ev.Record()), TenantID: uint(ev.TenantID), PeerAddr: ev.PeerAddr}
}

// verifyAuditChain answers POST /api/v1/audit-events/verify (a platform
// administrator's, action audit.verify): one part of the chain's
// verification, and its audited read event (ADR 0104 decision 10).
func (a *apiHandlers) verifyAuditChain(w http.ResponseWriter, r *http.Request) {
	var req dto.AuditVerifyRequest
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Optional: true}) {
		return
	}
	if req.Limit < 0 || req.Limit > store.AuditVerifyMaxRows {
		auditFieldInvalid(w, "limit", "must be 0 to "+strconv.Itoa(store.AuditVerifyMaxRows))
		return
	}
	var after *store.AuditChainLink
	if req.Cursor != nil {
		hash, err := hex.DecodeString(req.Cursor.Hash)
		if err != nil || len(hash) != 32 || req.Cursor.ID == 0 {
			auditFieldInvalid(w, "cursor", "must be the id and hex hash a verification returned")
			return
		}
		after = &store.AuditChainLink{ID: req.Cursor.ID, Hash: hash}
	}
	check, err := a.d.Store.VerifyAuditChain(r.Context(), after, req.Limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := dto.AuditVerifyResult{Checked: check.Checked, Done: check.Done, Start: chainLinkDTO(check.Start), Last: chainLinkDTO(check.Last),
		OldestAt: timeText(check.OldestAt), LatestAnchorAt: timeText(check.LatestAnchorAt)}
	result, code := store.AuditResultOK, ""
	if check.Broken != nil {
		out.Broken = &dto.AuditChainBroken{Code: check.Broken.Code(), Params: dto.AuditChainBrokenParams{ID: check.BrokenID}}
		result, code = store.AuditResultFailed, check.Broken.Code()
	}
	start := ""
	if check.Start != nil {
		start = strconv.FormatUint(check.Start.ID, 10)
	} else if check.Broken != nil {
		start = strconv.FormatUint(check.BrokenID, 10)
	}
	obj := store.AuditObject{}
	if start != "" {
		obj = store.AuditObject{Kind: store.AuditObjectAuditEvent, ID: start}
	}
	ctx, cancel := auditAppendContext(r)
	defer cancel()
	if err := a.d.Store.AppendAudit(ctx, a.audit(r), obj, result, code); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func chainLinkDTO(l *store.AuditChainLink) *dto.AuditChainLink {
	if l == nil {
		return nil
	}
	return &dto.AuditChainLink{ID: l.ID, Hash: hex.EncodeToString(l.Hash)}
}

func timeText(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}

// exportAuditEvents answers GET /api/v1/audit-events/export?from=&to= as
// NDJSON, one event a line, read a page at a time on the read pool. A
// platform administrator's export is a run of consecutive ids with every
// column (AuditExportEvent), which an outside tool verifies on its own; a
// tenant's holds the tenant's events, as the list answers them. Each export
// appends an audit.read event when it ends (ADR 0104 decision 10).
func (a *apiHandlers) exportAuditEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var from, to time.Time
	for _, b := range []struct {
		name string
		dst  *time.Time
	}{{"from", &from}, {"to", &to}} {
		if v := q.Get(b.name); v != "" {
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				auditFieldInvalid(w, b.name, "must be an RFC 3339 time")
				return
			}
			*b.dst = t
		}
	}
	platform, tenant := a.auditCaller(r)
	if q.Has("tenant_id") {
		auditFieldInvalid(w, "tenant_id", "an export is of every tenant, or of the caller's")
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	// The rows are streamed after the status, so whether the export
	// reached its end is said in a trailer: false when it stopped early (a
	// read failed, or the retention trim deleted rows it had not reached).
	w.Header().Set("Trailer", auditExportCompleteTrailer)
	var err error
	if platform {
		err = a.exportChain(w, r, from, to)
	} else {
		err = a.exportTenant(w, r, tenant, from, to)
	}
	w.Header().Set(auditExportCompleteTrailer, strconv.FormatBool(err == nil))
	result, code := store.AuditResultOK, ""
	if err != nil {
		result, code = store.AuditResultFailed, messages.GenericErrorCode(http.StatusInternalServerError)
		if a.d.Log != nil {
			a.d.Log.Warn("audit export ended early", "err", err)
		}
	}
	audit := a.auditAs(r, auth.ActionAuditRead.Name())
	ctx, cancel := auditAppendContext(r)
	defer cancel()
	if aerr := a.d.Store.AppendAudit(ctx, audit, store.AuditObject{}, result, code); aerr != nil && a.d.Log != nil {
		a.d.Log.Warn("audit export not recorded", "err", aerr)
	}
}

// auditExportCompleteTrailer is the export's trailer saying whether it
// reached its end.
const auditExportCompleteTrailer = "Gpuworks-Export-Complete"

// exportChain writes the platform administrator's export: a run of
// consecutive ids, ended early (store.ErrAuditExportCut) rather than with a
// gap when the trim deletes rows it has not reached.
func (a *apiHandlers) exportChain(w http.ResponseWriter, r *http.Request, from, to time.Time) error {
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	return a.d.Store.ExportAuditChainAcrossTenants(r.Context(), from, to, func(rows []store.AuditEvent) error {
		for _, ev := range rows {
			if err := enc.Encode(auditExportDTO(ev)); err != nil {
				return err
			}
		}
		flush(w)
		return nil
	})
}

// exportTenant writes a tenant's export, each event as the tenant's list
// answers it.
func (a *apiHandlers) exportTenant(w http.ResponseWriter, r *http.Request, tenant store.TenantID, from, to time.Time) error {
	var fromMS, toMS int64
	if !from.IsZero() {
		fromMS = from.UTC().UnixMilli()
	}
	if !to.IsZero() {
		toMS = to.UTC().UnixMilli()
	}
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	t := a.d.Store.InTenant(tenant)
	return t.ExportAuditEvents(r.Context(), fromMS, toMS, func(rows []store.AuditEvent) error {
		records, err := t.AuditRecordsAsTenant(r.Context(), rows)
		if err != nil {
			return err
		}
		for _, rec := range records {
			if err := enc.Encode(auditEventDTO(rec)); err != nil {
				return err
			}
		}
		flush(w)
		return nil
	})
}

// auditAppendTimeout bounds the append of an event in its own transaction:
// an audited read's, or an effect's (auditAfterEffect).
const auditAppendTimeout = 10 * time.Second

// auditAppendContext is the context an audited read or an effect appends
// its event in: r's, without its cancellation, so a client that hangs up
// once it has the rows, or while the effect runs, still leaves the event
// (ADR 0104 decisions 3 and 4: only a crash loses one).
func auditAppendContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), auditAppendTimeout)
}

func flush(w http.ResponseWriter) { _ = http.NewResponseController(w).Flush() }

// auditExportDTO is ev with every column, the hashes in hex.
func auditExportDTO(ev store.AuditEvent) dto.AuditExportEvent {
	out := dto.AuditExportEvent{
		ID: ev.ID, HashVersion: ev.HashVersion, PrevHash: hex.EncodeToString(ev.PrevHash), Hash: hex.EncodeToString(ev.Hash),
		AtMS: ev.At, TenantID: uint(ev.TenantID), ActorKind: ev.ActorKind, ActorUserID: ev.ActorUserID, ActorName: ev.ActorName,
		OnBehalfOf: ev.OnBehalfOf, Action: ev.Action, ObjectKind: ev.ObjectKind, ObjectID: ev.ObjectID, ObjectName: ev.ObjectName,
		Result: ev.Result, Code: ev.Code, RequestID: ev.RequestID, ClientAddr: ev.ClientAddr, PeerAddr: ev.PeerAddr, CredentialRef: ev.CredentialRef,
	}
	if ev.AnchorHash != nil {
		h := hex.EncodeToString(ev.AnchorHash)
		out.AnchorHash = &h
	}
	return out
}
