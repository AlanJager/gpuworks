package dto

// AuditEvent is one audit event as a tenant's read answers it (ADR 0104
// decision 7): no tenant, no socket peer, and none of the chain's columns.
// A column that is NULL is null.
type AuditEvent struct {
	// At is when the event was appended (RFC 3339, UTC, to the millisecond
	// the row stores).
	At string `json:"at"`
	// ActorKind is session, platform_token, api_key, system or extension;
	// ActorUserID the acting user (null for system and extension events);
	// ActorName the user's name then, or the system source's or
	// extension's.
	ActorKind   string `json:"actor_kind"`
	ActorUserID *uint  `json:"actor_user_id"`
	ActorName   string `json:"actor_name"`
	// ActorPlatformAdministrator is true when a tenant's read names the
	// actor only as a platform administrator: the acting user is not an
	// account of the tenant. ActorUserID and ActorName, ClientAddr and
	// CredentialRef are then empty. Always false in a platform
	// administrator's read, which names every actor.
	ActorPlatformAdministrator bool    `json:"actor_platform_administrator"`
	OnBehalfOf                 *string `json:"on_behalf_of"`
	Action                     string  `json:"action"`
	ObjectKind                 *string `json:"object_kind"`
	ObjectID                   *string `json:"object_id"`
	ObjectName                 *string `json:"object_name"`
	// Result is ok, refused or failed; Code the product code of one that is
	// not ok.
	Result        string  `json:"result"`
	Code          *string `json:"code"`
	RequestID     *string `json:"request_id"`
	ClientAddr    *string `json:"client_addr"`
	CredentialRef *string `json:"credential_ref"`
}

// PlatformAuditEvent is an audit event as a platform administrator's read
// answers it: with its tenant and the socket peer it came through (null when
// that was the client).
type PlatformAuditEvent struct {
	AuditEvent
	TenantID uint    `json:"tenant_id"`
	PeerAddr *string `json:"peer_addr"`
}

// AuditEventList is a page of a tenant's audit events, newest first, and the
// cursor of the next page (null on the last).
type AuditEventList struct {
	Items []AuditEvent `json:"items"`
	Next  *string      `json:"next"`
}

// PlatformAuditEventList is a page of a platform administrator's read.
type PlatformAuditEventList struct {
	Items []PlatformAuditEvent `json:"items"`
	Next  *string              `json:"next"`
}

// AuditChainLink names a row of the chain: its id and hash (hex).
type AuditChainLink struct {
	ID   uint64 `json:"id"`
	Hash string `json:"hash"`
}

// AuditVerifyRequest is a verification call: after the cursor the previous
// call returned (null to start from the oldest row), at most limit rows
// (100000 when 0).
type AuditVerifyRequest struct {
	Cursor *AuditChainLink `json:"cursor"`
	Limit  int             `json:"limit"`
}

// AuditVerifyResult is what a verification call found: how many rows it
// rechecked, the first and the last (the next call's cursor, and the chain
// head once done), whether it reached the head, the break when one was met
// (AUDIT_CHAIN_BROKEN with the id of the first row that does not link), and
// when the oldest remaining row and the latest trim anchor were appended,
// to compare with audit_days (RFC 3339; null without rows or anchors).
type AuditVerifyResult struct {
	Checked        int64             `json:"checked"`
	Start          *AuditChainLink   `json:"start"`
	Last           *AuditChainLink   `json:"last"`
	Done           bool              `json:"done"`
	Broken         *AuditChainBroken `json:"broken"`
	OldestAt       *string           `json:"oldest_at"`
	LatestAnchorAt *string           `json:"latest_anchor_at"`
}

// AuditChainBroken is the finding of a broken chain: the code
// AUDIT_CHAIN_BROKEN and the id of the first event that does not link.
type AuditChainBroken struct {
	Code   string                 `json:"code"`
	Params AuditChainBrokenParams `json:"params"`
}

// AuditChainBrokenParams are AUDIT_CHAIN_BROKEN's parameters.
type AuditChainBrokenParams struct {
	ID uint64 `json:"id"`
}

// AuditExportEvent is one line of a platform administrator's export: every
// column, the chain's in hex, so an outside tool verifies the run of rows
// with nothing else (docs/reference/audit-events.md).
type AuditExportEvent struct {
	ID          uint64 `json:"id"`
	HashVersion int    `json:"hash_version"`
	PrevHash    string `json:"prev_hash"`
	Hash        string `json:"hash"`
	// AtMS is the stored value (Unix ms), which the encoding hashes.
	AtMS          int64   `json:"at_ms"`
	TenantID      uint    `json:"tenant_id"`
	ActorKind     string  `json:"actor_kind"`
	ActorUserID   *uint   `json:"actor_user_id"`
	ActorName     string  `json:"actor_name"`
	OnBehalfOf    *string `json:"on_behalf_of"`
	Action        string  `json:"action"`
	ObjectKind    *string `json:"object_kind"`
	ObjectID      *string `json:"object_id"`
	ObjectName    *string `json:"object_name"`
	Result        string  `json:"result"`
	Code          *string `json:"code"`
	RequestID     *string `json:"request_id"`
	ClientAddr    *string `json:"client_addr"`
	PeerAddr      *string `json:"peer_addr"`
	CredentialRef *string `json:"credential_ref"`
	AnchorHash    *string `json:"anchor_hash"`
}
