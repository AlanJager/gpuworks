package store

// AuditEvent is one audit event (ADR 0104 decision 1): a write that
// happened, or a write request that was refused or failed, with who made it,
// in which tenant, on what, and how it ended. Rows are only appended, through
// appendAuditEvent, and only the retention trim deletes them (decision 6).
// Every row is a link of one hash chain over the whole installation
// (decision 9): Hash is SHA-256 of PrevHash and the row's canonical encoding
// (auditEncodingV1).
//
// Ownership: tenant.
type AuditEvent struct {
	// ID is the chain position: the head's id plus one, written explicitly
	// by appendAuditEvent, never by the database.
	ID uint64 `gorm:"primaryKey;autoIncrement:false"`
	// At is when the row was appended, in Unix milliseconds UTC; a refusal
	// the queue writes later keeps the time of the refusal.
	At int64 `gorm:"not null"`
	// TenantID is the tenant of the object (the default tenant for platform
	// data), or the caller's when the request was refused before an object.
	TenantID TenantID `gorm:"not null"`
	// ActorKind is one of the AuditActor values; ActorUserID the acting
	// user, empty for system and extension events; ActorName the user's name
	// then, or the system source's or extension's name.
	ActorKind   string `gorm:"not null"`
	ActorUserID *uint
	ActorName   string `gorm:"not null"`
	// OnBehalfOf is the agent that sent the request for the user: an
	// extension id, assistant or mcp; empty when the user sent it.
	OnBehalfOf *string
	// Action is an ADR 0101 action name, an audit-only name, or an
	// extension's <id>.<verb>.
	Action string `gorm:"not null"`
	// ObjectKind (lower_snake, one of the AuditObject kinds), ObjectID (the
	// stable id as text) and ObjectName (its name then); empty for an event
	// of a route without an object.
	ObjectKind *string
	ObjectID   *string
	ObjectName *string
	// Result is ok, refused or failed; Code the product code of a result
	// that is not ok.
	Result string `gorm:"not null"`
	Code   *string
	// RequestID is the request's id (the access log's), empty for system
	// events.
	RequestID *string
	// ClientAddr is the client as auth.ProxyTrust.ClientAddr resolves it,
	// PeerAddr the socket peer when it is not the client, CredentialRef the
	// reference of the credential used (never the credential or its hash).
	ClientAddr    *string
	PeerAddr      *string
	CredentialRef *string
	// HashVersion is the canonical encoding's version; PrevHash the previous
	// row's Hash (32 zero bytes for the first row, or the anchor's
	// AnchorHash after a trim), Hash this row's link.
	HashVersion int    `gorm:"not null"`
	PrevHash    []byte `gorm:"not null"`
	Hash        []byte `gorm:"not null"`
	// AnchorHash is set only on the anchor a trim batch leaves (action
	// audit.trim): the Hash of the last row it deleted.
	AnchorHash []byte
}

// TableName is the audit events table.
func (AuditEvent) TableName() string { return "audit_events" }

// The actor kinds of an audit event (ADR 0104 decision 1).
const (
	AuditActorSession       = "session"
	AuditActorPlatformToken = "platform_token"
	AuditActorAPIKey        = "api_key"
	AuditActorSystem        = "system"
	AuditActorExtension     = "extension"
)

// The results of an audit event.
const (
	AuditResultOK      = "ok"
	AuditResultRefused = "refused"
	AuditResultFailed  = "failed"
)

// The system sources of an audit event (ADR 0104 decision 4), a closed set:
// the actor name of a system event. Automation, plugin_maintenance and
// held_actions are reserved for the events that ADR's implementation status
// lists as not done yet; nothing records them today.
const (
	AuditSourceAutomation        = "automation"
	AuditSourceResetPassword     = "reset_password"
	AuditSourceSeed              = "seed"
	AuditSourcePluginMaintenance = "plugin_maintenance"
	AuditSourceHeldActions       = "held_actions"
	AuditSourceRetention         = "retention"
)

// The agents that may send a request for a user, other than an extension
// (ADR 0104 decision 1).
const (
	AuditOnBehalfOfAssistant = "assistant"
	AuditOnBehalfOfMCP       = "mcp"
)

// auditTextLimits are the byte limits of the text columns (ADR 0104
// decision 1): the actor's name as users.username's 64 bytes, a request id
// as the extension principal's 128. A longer value is cut at a rune
// boundary before the row is hashed, so the stored text is what was hashed.
var auditTextLimits = struct {
	actorName, onBehalfOf, action, objectKind, objectID, objectName, code, requestID, addr, credential int
}{
	actorName: 64, onBehalfOf: 64, action: 128, objectKind: 32, objectID: 128, objectName: 255,
	code: 64, requestID: 128, addr: 64, credential: 64,
}

// auditHashSize is the size of a chain hash (SHA-256).
const auditHashSize = 32
