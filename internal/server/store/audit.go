package store

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"gorm.io/gorm"
)

// Audit is who makes a management write and how it reached the server (ADR
// 0104 decision 2): the api builds it from the request (the identity
// managementAuth resolved, the route's action, the request id, the client
// address and the credential reference) and passes it as the first argument
// of the Store method that writes, which appends one event per object the
// request names in the write's own transaction (recordAudit). The internal
// paths (controller, reconcile, scheduling) never take one: they share the
// unexported transaction functions, so an internal write is never recorded
// as a management write, and a management entry cannot forget its event
// without failing to compile.
type Audit struct {
	// Tenant is the caller's tenant: where an event goes whose object does
	// not name one (a refusal before any object was resolved).
	Tenant TenantID
	// ActorKind is one of the AuditActor values; ActorUserID the acting user
	// (0 for system and extension events); ActorName the user's name, or the
	// system source's or extension's.
	ActorKind   string
	ActorUserID uint
	ActorName   string
	// OnBehalfOf is the agent that sent the request for the user: an
	// extension id, AuditOnBehalfOfAssistant or AuditOnBehalfOfMCP; empty
	// when the user sent it.
	OnBehalfOf string
	// Action is the route's action (ADR 0101), an audit-only name, or an
	// extension's.
	Action string
	// RequestID is the request's id; empty for system events.
	RequestID string
	// ClientAddr, PeerAddr and CredentialRef are where the request came from
	// and with which credential, as the access log names them; PeerAddr is
	// empty unless it differs from ClientAddr.
	ClientAddr, PeerAddr, CredentialRef string
	// Mark is the request's mark (AuditMark), set once an event of this
	// request committed; nil outside a request.
	Mark *AuditMark
}

// AuditObject is what an event is about: its kind (lower_snake, one of the
// AuditObject kinds), its stable id as text and its name then. Tenant is
// the object's tenant when the object is tenant data that stores one (an
// account); zero means platform data, or tenant data whose table carries no
// tenant yet, both of which record in the default tenant (ADR 0104
// decision 1).
type AuditObject struct {
	Kind, ID, Name string
	Tenant         TenantID
}

// The object kinds of audit events: a closed set (ADR 0104 decision 1).
const (
	AuditObjectUser              = "user"
	AuditObjectIdentity          = "user_identity"
	AuditObjectPlatformToken     = "platform_token"
	AuditObjectAPIKey            = "api_key"
	AuditObjectSession           = "management_session"
	AuditObjectNode              = "node"
	AuditObjectDeployment        = "deployment"
	AuditObjectSetting           = "setting"
	AuditObjectPriorityClass     = "priority_class"
	AuditObjectSSHKey            = "ssh_key"
	AuditObjectModel             = "model"
	AuditObjectStorage           = "storage"
	AuditObjectProvider          = "provider"
	AuditObjectKubeCluster       = "kube_cluster"
	AuditObjectSlurmCluster      = "slurm_cluster"
	AuditObjectPlugin            = "plugin"
	AuditObjectPluginOverride    = "plugin_override"
	AuditObjectPullCredential    = "pull_credential"
	AuditObjectPullProxy         = "pull_proxy"
	AuditObjectPullRule          = "pull_source_rule"
	AuditObjectSyncGroup         = "sync_group"
	AuditObjectAIConfig          = "ai_config"
	AuditObjectImage             = "image"
	AuditObjectImageSeries       = "image_series"
	AuditObjectNetwork           = "network"
	AuditObjectInferenceTemplate = "inference_template"
	AuditObjectBenchmark         = "benchmark"
	AuditObjectAgentUpgrade      = "agent_upgrade"
	AuditObjectTenant            = "tenant"
)

// auditObjectKinds is the closed set recordAudit accepts.
var auditObjectKinds = map[string]bool{
	AuditObjectUser: true, AuditObjectIdentity: true, AuditObjectPlatformToken: true, AuditObjectAPIKey: true,
	AuditObjectSession: true, AuditObjectNode: true, AuditObjectDeployment: true, AuditObjectSetting: true,
	AuditObjectPriorityClass: true, AuditObjectSSHKey: true,
	AuditObjectModel: true, AuditObjectStorage: true, AuditObjectProvider: true, AuditObjectKubeCluster: true,
	AuditObjectSlurmCluster: true, AuditObjectPlugin: true, AuditObjectPluginOverride: true, AuditObjectPullCredential: true,
	AuditObjectPullProxy: true, AuditObjectPullRule: true, AuditObjectSyncGroup: true,
	AuditObjectAIConfig: true, AuditObjectImage: true, AuditObjectImageSeries: true, AuditObjectNetwork: true, AuditObjectInferenceTemplate: true, AuditObjectBenchmark: true, AuditObjectAgentUpgrade: true,
	AuditObjectAuditEvent: true, AuditObjectTenant: true,
}

// AuditObjectID is the text of a numeric object id.
func AuditObjectID(id uint) string { return strconv.FormatUint(uint64(id), 10) }

// AuditMark is a request's record of its events: the Store marks it once the
// transaction that appended an event committed. After a write route answered
// 2xx, a mark without an event means the write path appended none; the
// middleware then appends a route-level event so the write is not without
// one (ADR 0104 decision 3), unless the mark says the write found nothing
// to change (Unchanged). It also keeps the tenants of the events not yet
// committed, so the store announces each on the bus once they are
// (AuditEventTopic).
type AuditMark struct {
	mu        sync.Mutex
	pending   []TenantID
	committed int
	unchanged bool
}

// NewAuditMark is the mark of a new request.
func NewAuditMark() *AuditMark { return &AuditMark{} }

// Committed is how many events of the request committed.
func (m *AuditMark) Committed() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.committed
}

// Unchanged reports that an audited write of the request committed without
// an event, or returned before writing, because it found nothing to change
// (a repeated cancel, a batch whose every item was refused): there is no
// write to record (ADR 0104 decision 2).
func (m *AuditMark) Unchanged() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.unchanged
}

// NoteUnchanged marks a's request as having found nothing to change, for a
// write path that returns before its transaction (Unchanged).
func (a Audit) NoteUnchanged() {
	if a.Mark == nil {
		return
	}
	a.Mark.mu.Lock()
	a.Mark.unchanged = true
	a.Mark.mu.Unlock()
}

func (m *AuditMark) appended(tenant TenantID) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.pending = append(m.pending, tenant)
	m.mu.Unlock()
}

// settled moves the events appended since the last call to committed when
// the transaction committed (err nil) and returns their tenants, and forgets
// them when it did not. A transaction that committed without an event found
// nothing to change (Unchanged).
func (m *AuditMark) settled(err error) []TenantID {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := m.pending
	m.pending = nil
	if err != nil {
		return nil
	}
	if len(pending) == 0 {
		m.unchanged = true
	}
	m.committed += len(pending)
	return pending
}

// settleAudit ends a transaction that recorded a's events: with err nil it
// committed, so the events count for the request and their tenants are
// announced (AuditEventTopic). Every Store method that calls recordAudit
// returns through it.
func (s *Store) settleAudit(a Audit, err error) error {
	s.publishAuditEvents(a.Mark.settled(err)...)
	return err
}

// SystemAudit is the Audit of the platform acting from a closed source (ADR
// 0104 decision 4: automation, reset_password, seed, plugin_maintenance,
// held_actions, retention) in the default tenant, with no request.
func SystemAudit(source, action string) Audit {
	return Audit{Tenant: DefaultTenantID, ActorKind: AuditActorSystem, ActorName: source, Action: action, Mark: NewAuditMark()}
}

// recordAudit appends the ok event of a's write on obj in tx, the write's own
// transaction: the write and its event commit or roll back together (ADR
// 0104 decision 2). It is the only way a management write records itself.
func (s *Store) recordAudit(tx *gorm.DB, a Audit, obj AuditObject) error {
	if obj.Kind != "" && !auditObjectKinds[obj.Kind] {
		return errAuditRowInvalid
	}
	row := a.row(obj, AuditResultOK, "")
	if err := appendAuditEvent(tx, s, row); err != nil {
		return err
	}
	a.Mark.appended(row.TenantID)
	return nil
}

// recordAudits appends the ok events of a's write on each of objs, each in
// its object's tenant, in tx, the write's own transaction: one read of the
// chain's head and, for each tenant, one insert per 50 of its objects
// (appendAuditEvents).
func (s *Store) recordAudits(tx *gorm.DB, a Audit, objs []AuditObject) error {
	rows := make([]*AuditEvent, 0, len(objs))
	at := time.Now().UTC()
	for _, obj := range objs {
		if obj.Kind != "" && !auditObjectKinds[obj.Kind] {
			return errAuditRowInvalid
		}
		rows = append(rows, a.rowAt(at, obj, AuditResultOK, ""))
	}
	if err := appendAuditEvents(tx, s, rows); err != nil {
		return err
	}
	for _, row := range rows {
		a.Mark.appended(row.TenantID)
	}
	return nil
}

// row is the event of a on obj with result and code, appended now.
func (a Audit) row(obj AuditObject, result, code string) *AuditEvent {
	return a.rowAt(time.Now().UTC(), obj, result, code)
}

func (a Audit) rowAt(at time.Time, obj AuditObject, result, code string) *AuditEvent {
	tenant := obj.Tenant
	if tenant == 0 {
		tenant = DefaultTenantID
		if obj.Kind == "" && a.Tenant != 0 {
			tenant = a.Tenant
		}
	}
	row := &AuditEvent{
		At: at.UTC().UnixMilli(), TenantID: tenant, ActorKind: a.ActorKind, ActorName: a.ActorName,
		OnBehalfOf: nonEmpty(a.OnBehalfOf), Action: a.Action, Result: result, Code: nonEmpty(code),
		ObjectKind: nonEmpty(obj.Kind), ObjectID: nonEmpty(obj.ID), ObjectName: nonEmpty(obj.Name),
		RequestID: nonEmpty(a.RequestID), ClientAddr: nonEmpty(a.ClientAddr), PeerAddr: nonEmpty(a.PeerAddr),
		CredentialRef: nonEmpty(a.CredentialRef),
	}
	if a.ActorUserID != 0 {
		id := a.ActorUserID
		row.ActorUserID = &id
	}
	return row
}

// nonEmpty is s as a nullable column: NULL when empty (ADR 0104 decision 9:
// "empty" in the ADR is NULL, never the empty string).
func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// userAuditObject is the account u as an audit object: its id, its username
// then, in its tenant.
func userAuditObject(u *User) AuditObject {
	return AuditObject{Kind: AuditObjectUser, ID: AuditObjectID(u.ID), Name: u.Username, Tenant: u.TenantID}
}

// tenantAuditObject is tenant t as an audit object: its id and its slug,
// which never changes. A tenant is platform data, so its events are in the
// default tenant.
func tenantAuditObject(t TenantSummary) AuditObject {
	return AuditObject{Kind: AuditObjectTenant, ID: AuditObjectID(uint(t.ID)), Name: t.Slug}
}

// AppendAudit appends a's event on obj with result and code in its own
// transaction (ADR 0104 decisions 2 and 4): for a write whose effect is not
// in the core database (an RPC to an agent, a cloud API, a file), after the
// effect returned; for an audited read, after the read. An effect that
// completes while the process stops before this append is not recorded.
func (s *Store) AppendAudit(ctx context.Context, a Audit, obj AuditObject, result, code string) error {
	if obj.Kind != "" && !auditObjectKinds[obj.Kind] {
		return errAuditRowInvalid
	}
	row := a.row(obj, result, code)
	return s.settleAudit(a, s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := appendAuditEvent(tx, s, row); err != nil {
			return err
		}
		a.Mark.appended(row.TenantID)
		return nil
	}))
}

// settingAuditObject is setting key as an audit object: platform data.
func settingAuditObject(key SettingKey) AuditObject {
	return AuditObject{Kind: AuditObjectSetting, ID: string(key), Name: string(key)}
}

// platformTokenAuditObject is token t as an audit object in the token's
// tenant, named by its name; never the token or its hash.
func platformTokenAuditObject(t *PlatformToken) AuditObject {
	return AuditObject{Kind: AuditObjectPlatformToken, ID: AuditObjectID(t.ID), Name: t.Name, Tenant: t.TenantID}
}

// apiKeyAuditObject is key k as an audit object in the key's tenant: its
// prefix, which the console shows, and its name; never the key or its hash.
func apiKeyAuditObject(k *APIKey) AuditObject {
	return AuditObject{Kind: AuditObjectAPIKey, ID: k.Prefix, Name: k.Name, Tenant: TenantID(k.TenantID)}
}

// priorityClassAuditObject is class name as an audit object.
func priorityClassAuditObject(name string) AuditObject {
	return AuditObject{Kind: AuditObjectPriorityClass, ID: name, Name: name}
}

// nodeAuditObject is node n as an audit object: platform data, named by its
// UUID and its display name (its hostname until it has one).
func nodeAuditObject(n *Node) AuditObject {
	name := n.Name
	if name == "" {
		name = n.Hostname
	}
	return AuditObject{Kind: AuditObjectNode, ID: n.UUID, Name: name}
}

// deploymentAuditObject is the deployment ref names as an audit object in
// the deployment's tenant, named by its name then.
func deploymentAuditObject(ref DeploymentReference) AuditObject {
	return AuditObject{Kind: AuditObjectDeployment, ID: AuditObjectID(ref.ID), Name: ref.Name, Tenant: ref.TenantID}
}

// errUnchanged is what an auditedWrite's write returns when it found
// nothing to change: the transaction commits with no event, so the mark
// reads unchanged (AuditMark.settled).
var errUnchanged = errors.New("store: nothing to change")

// auditedWrite runs write in one transaction and appends a's event on the
// object write names in the same transaction (ADR 0104 decision 2): the
// write and its event commit or roll back together. A write that returns
// errUnchanged records nothing.
func (s *Store) auditedWrite(a Audit, write func(tx *gorm.DB) (AuditObject, error)) error {
	return s.settleAudit(a, s.db.Transaction(func(tx *gorm.DB) error {
		obj, err := write(tx)
		if errors.Is(err, errUnchanged) {
			return nil
		}
		if err != nil {
			return err
		}
		return s.recordAudit(tx, a, obj)
	}))
}
