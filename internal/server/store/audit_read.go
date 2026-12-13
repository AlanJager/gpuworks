package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// The reads of the audit events (ADR 0104 decision 7). A tenant's are on its
// handle (TenantStore.AuditEvents); the cross-tenant view is
// AuditEventsAcrossTenants. Both go newest first by (at, id), a page of at
// most AuditPageMax, after an opaque cursor sealed with the server's
// secretbox, so a tenant's cursor reveals no id: ids count every tenant's
// rows. Every filter has its index (decision 8); the cross-tenant view needs
// a tenant to filter by action or object.

// AuditPageMax is the most events one page holds; AuditPageDefault a page
// without a limit.
const (
	AuditPageMax     = 200
	AuditPageDefault = 50
)

// AuditFilter narrows a read. Zero values do not filter. FromMS and ToMS
// bound at (Unix ms, from inclusive, to exclusive).
type AuditFilter struct {
	FromMS, ToMS int64
	ActorUserID  uint
	Action       string
	ObjectKind   string
	ObjectID     string
	Result       string
	// ClientAddr and CredentialRef are a platform administrator's filters
	// (the API refuses them to anyone else).
	ClientAddr, CredentialRef string
}

// Errors of a read's input.
var (
	// ErrAuditCursorInvalid: the cursor was not issued by this server for
	// this scope.
	ErrAuditCursorInvalid = errors.New("audit cursor is not valid here")
	// ErrAuditFilterNeedsTenant: the cross-tenant view was asked to filter by
	// action or object without a tenant.
	ErrAuditFilterNeedsTenant = errors.New("filtering by action or object across tenants needs a tenant")
)

// auditCursor is where a page ends: the (at, id) of its last row, and the
// scope it was read in (the tenant, or 0 across tenants).
type auditCursor struct {
	scope TenantID
	at    int64
	id    uint64
}

// auditCursorBox is the box cursors are sealed with: the server's secretbox,
// or a key drawn for this process when the store has none (a cursor then
// lasts as long as the process).
func (s *Store) auditCursorBox() (*auth.Secretbox, error) {
	if s.secretbox != nil {
		return s.secretbox, nil
	}
	processCursorBox.once.Do(func() {
		processCursorBox.box, processCursorBox.err = auth.NewSecretbox(auth.NewToken(32))
	})
	return processCursorBox.box, processCursorBox.err
}

var processCursorBox struct {
	once sync.Once
	box  *auth.Secretbox
	err  error
}

func (s *Store) sealAuditCursor(c auditCursor) (string, error) {
	box, err := s.auditCursorBox()
	if err != nil {
		return "", err
	}
	sealed, err := box.Encrypt([]byte(fmt.Sprintf("a1|%d|%d|%d", c.scope, c.at, c.id)))
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func (s *Store) openAuditCursor(text string, scope TenantID) (*auditCursor, error) {
	if text == "" {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil {
		return nil, ErrAuditCursorInvalid
	}
	box, err := s.auditCursorBox()
	if err != nil {
		return nil, err
	}
	plain, err := box.Decrypt(base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		return nil, ErrAuditCursorInvalid
	}
	parts := strings.Split(string(plain), "|")
	if len(parts) != 4 || parts[0] != "a1" {
		return nil, ErrAuditCursorInvalid
	}
	sc, err1 := strconv.ParseUint(parts[1], 10, 64)
	at, err2 := strconv.ParseInt(parts[2], 10, 64)
	id, err3 := strconv.ParseUint(parts[3], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || TenantID(sc) != scope {
		return nil, ErrAuditCursorInvalid
	}
	return &auditCursor{scope: scope, at: at, id: id}, nil
}

// AuditPage is one page of a read: the events, newest first, and the cursor
// of the next page ("" when this is the last).
type AuditPage struct {
	Events []AuditEvent
	Next   string
}

// AuditEvents is a page of the tenant's audit events after cursor (ADR 0104
// decision 7): at most limit (AuditPageDefault when 0, never above
// AuditPageMax), newest first.
func (t *TenantStore) AuditEvents(ctx context.Context, f AuditFilter, cursor string, limit int) (AuditPage, error) {
	after, err := t.s.openAuditCursor(cursor, t.id)
	if err != nil {
		return AuditPage{}, err
	}
	limit = auditPageLimit(limit)
	var rows []AuditEvent
	if err := t.auditEvents(t.reader().WithContext(ctx)).Scopes(auditPageScope(f, after, limit)).Find(&rows).Error; err != nil {
		return AuditPage{}, err
	}
	return t.s.auditPage(rows, t.id, limit)
}

// AuditEventsAcrossTenants is AuditEvents over every tenant, or over tenant
// when it is not 0: the platform administrator's view (ADR 0094 decision
// 9.3). Filtering by action or object needs a tenant
// (ErrAuditFilterNeedsTenant): without one only the at index would serve it.
func (s *Store) AuditEventsAcrossTenants(ctx context.Context, tenant TenantID, f AuditFilter, cursor string, limit int) (AuditPage, error) {
	if tenant == 0 && (f.Action != "" || f.ObjectKind != "" || f.ObjectID != "") {
		return AuditPage{}, ErrAuditFilterNeedsTenant
	}
	if tenant != 0 {
		return s.InTenant(tenant).AuditEvents(ctx, f, cursor, limit)
	}
	after, err := s.openAuditCursor(cursor, 0)
	if err != nil {
		return AuditPage{}, err
	}
	limit = auditPageLimit(limit)
	var rows []AuditEvent
	if err := acrossTenants(s.reader().WithContext(ctx)).auditEvents().Scopes(auditPageScope(f, after, limit)).Find(&rows).Error; err != nil {
		return AuditPage{}, err
	}
	return s.auditPage(rows, 0, limit)
}

func auditPageLimit(limit int) int {
	if limit <= 0 {
		return AuditPageDefault
	}
	return min(limit, AuditPageMax)
}

// auditPageScope narrows a statement on audit_events, already scoped to its
// tenant or across tenants, by f and the cursor, newest first, one row past
// the page to tell whether another follows.
func auditPageScope(f AuditFilter, after *auditCursor, limit int) func(*gorm.DB) *gorm.DB {
	return func(q *gorm.DB) *gorm.DB {
		q = applyAuditFilter(q, f)
		if after != nil {
			q = q.Where("at < ? OR (at = ? AND id < ?)", after.at, after.at, after.id)
		}
		return q.Order("at DESC").Order("id DESC").Limit(limit + 1)
	}
}

// auditPage cuts rows to the page and seals the cursor of the next.
func (s *Store) auditPage(rows []AuditEvent, scope TenantID, limit int) (AuditPage, error) {
	out := AuditPage{Events: rows}
	if len(rows) > limit {
		out.Events = rows[:limit]
		last := out.Events[limit-1]
		next, err := s.sealAuditCursor(auditCursor{scope: scope, at: last.At, id: last.ID})
		if err != nil {
			return AuditPage{}, err
		}
		out.Next = next
	}
	return out, nil
}

// applyAuditFilter adds f's conditions to q.
func applyAuditFilter(q *gorm.DB, f AuditFilter) *gorm.DB {
	if f.FromMS != 0 {
		q = q.Where("at >= ?", f.FromMS)
	}
	if f.ToMS != 0 {
		q = q.Where("at < ?", f.ToMS)
	}
	if f.ActorUserID != 0 {
		q = q.Where("actor_user_id = ?", f.ActorUserID)
	}
	if f.Action != "" {
		q = q.Where("action = ?", f.Action)
	}
	if f.ObjectKind != "" {
		q = q.Where("object_kind = ?", f.ObjectKind)
	}
	if f.ObjectID != "" {
		q = q.Where("object_id = ?", f.ObjectID)
	}
	if f.Result != "" {
		q = q.Where("result = ?", f.Result)
	}
	if f.ClientAddr != "" {
		q = q.Where("client_addr = ?", f.ClientAddr)
	}
	if f.CredentialRef != "" {
		q = q.Where("credential_ref = ?", f.CredentialRef)
	}
	return q
}

// AuditExportPage is how many rows one read of an export takes.
const AuditExportPage = 500

// AuditExportRangeAcrossTenants is the run of ids a platform administrator's
// export from from to to covers (ADR 0104 decision 10): from the first row,
// in (at, id) order, at or after from, to the row before the first at or
// after to; a zero to runs to the head. First is 0 when the range is empty.
// A range that follows another, its from the other's to, starts where that
// one ended: no gap, so each verifies on its own.
func (s *Store) AuditExportRangeAcrossTenants(ctx context.Context, from, to time.Time) (first, last uint64, err error) {
	start, ok, err := s.auditBoundary(ctx, from)
	if err != nil || !ok {
		return 0, 0, err
	}
	last = ^uint64(0) >> 1
	if !to.IsZero() {
		end, ok, err := s.auditBoundary(ctx, to)
		if err != nil {
			return 0, 0, err
		}
		if ok {
			if end <= start {
				return 0, 0, nil
			}
			last = end - 1
		}
	}
	return start, last, nil
}

// auditBoundary is the id of the first row, in (at, id) order, with at not
// before t: one lookup on the (at) index.
func (s *Store) auditBoundary(ctx context.Context, t time.Time) (uint64, bool, error) {
	var ids []uint64
	q := acrossTenants(s.reader().WithContext(ctx)).auditEvents()
	if !t.IsZero() {
		q = q.Where("at >= ?", t.UTC().UnixMilli())
	}
	if err := q.Order("at ASC").Order("id ASC").Limit(1).Pluck("id", &ids).Error; err != nil || len(ids) == 0 {
		return 0, false, err
	}
	return ids[0], true, nil
}

// AuditExportRowsAcrossTenants reads the next rows of a platform
// administrator's export, in id order, after the id after and up to last, at
// most AuditExportPage.
func (s *Store) AuditExportRowsAcrossTenants(ctx context.Context, after, last uint64) ([]AuditEvent, error) {
	var rows []AuditEvent
	err := acrossTenants(s.reader().WithContext(ctx)).auditEvents().Where("id > ? AND id <= ?", after, last).
		Order("id ASC").Limit(AuditExportPage).Find(&rows).Error
	return rows, err
}

// AuditExportRows reads the next rows of the tenant's export: at in [from,
// to) (to 0: no end), in (at, id) order after (afterAt, afterID), at most
// AuditExportPage. A tenant's export is not verifiable (decision 10), so it
// follows its own index rather than the chain's ids.
func (t *TenantStore) AuditExportRows(ctx context.Context, fromMS, toMS, afterAt int64, afterID uint64) ([]AuditEvent, error) {
	q := t.auditEvents(t.reader().WithContext(ctx)).Where("at >= ?", fromMS)
	if toMS != 0 {
		q = q.Where("at < ?", toMS)
	}
	if afterID != 0 {
		q = q.Where("at > ? OR (at = ? AND id > ?)", afterAt, afterAt, afterID)
	}
	var rows []AuditEvent
	err := q.Order("at ASC").Order("id ASC").Limit(AuditExportPage).Find(&rows).Error
	return rows, err
}

// AuditRecord is an audit event as a tenant-scoped read hands it out (ADR
// 0104 decision 10): without the chain's columns, which would tell how many
// events other tenants appended in between.
type AuditRecord struct {
	At                                         time.Time
	ActorKind                                  string
	ActorUserID                                *uint
	ActorName                                  string
	OnBehalfOf                                 *string
	Action                                     string
	ObjectKind, ObjectID, ObjectName           *string
	Result                                     string
	Code, RequestID, ClientAddr, CredentialRef *string
}

// Record is ev without its chain columns, its tenant and its socket peer.
func (ev AuditEvent) Record() AuditRecord {
	return AuditRecord{
		At: time.UnixMilli(ev.At).UTC(), ActorKind: ev.ActorKind, ActorUserID: ev.ActorUserID, ActorName: ev.ActorName,
		OnBehalfOf: ev.OnBehalfOf, Action: ev.Action, ObjectKind: ev.ObjectKind, ObjectID: ev.ObjectID, ObjectName: ev.ObjectName,
		Result: ev.Result, Code: ev.Code, RequestID: ev.RequestID, ClientAddr: ev.ClientAddr, CredentialRef: ev.CredentialRef,
	}
}

// AuditChainAcrossTenants reads up to limit events (at most AuditPageMax)
// after the id after, in id order, every tenant's and with the chain's
// columns: the read of an extension that signs or forwards the chain (ADR
// 0104 decision 7), which pages through it and never takes the whole table.
func (s *Store) AuditChainAcrossTenants(ctx context.Context, after uint64, limit int) ([]AuditEvent, error) {
	limit = auditPageLimit(limit)
	var rows []AuditEvent
	err := acrossTenants(s.reader().WithContext(ctx)).auditEvents().Where("id > ?", after).Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}
