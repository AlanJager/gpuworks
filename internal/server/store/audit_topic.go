package store

import (
	"slices"
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// AuditEventTopic is the bus topic that says a tenant has new audit events
// (ADR 0104 decision 7): the key is the tenant's id, the reason
// AuditEventsAppended, published after the transaction that appended them
// commits. Read it with AuditEventChangeOf. Like every topic a subscriber
// that falls behind gets each tenant's latest event only, which is all it
// says: a reader reads the table for what is new.
const AuditEventTopic = "audit_event"

// AuditEventsAppended is the reason of every AuditEventTopic event.
const AuditEventsAppended = "appended"

// AuditEventChange is one AuditEventTopic event: the tenant with new events.
type AuditEventChange struct{ Tenant TenantID }

// AuditEventChangeOf reads an AuditEventTopic event; ok is false for an event
// of any other topic, or one it cannot read.
func AuditEventChangeOf(ev bus.Event) (AuditEventChange, bool) {
	if ev.Topic != AuditEventTopic || ev.Reason != AuditEventsAppended {
		return AuditEventChange{}, false
	}
	id, err := strconv.ParseUint(ev.Key, 10, 0)
	if err != nil || id == 0 {
		return AuditEventChange{}, false
	}
	return AuditEventChange{Tenant: TenantID(id)}, true
}

// publishAuditEvents announces, after their commit, that each of tenants has
// new events, once per tenant.
func (s *Store) publishAuditEvents(tenants ...TenantID) {
	if s.Bus == nil || len(tenants) == 0 {
		return
	}
	slices.Sort(tenants)
	for _, t := range slices.Compact(tenants) {
		s.Bus.Publish(bus.Event{Topic: AuditEventTopic, Key: strconv.FormatUint(uint64(t), 10), Reason: AuditEventsAppended})
	}
}
