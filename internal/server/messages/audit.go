package messages

import "strconv"

// Codes of the audit events (ADR 0104).
const (
	// ErrorAuditChainBroken: the audit events' hash chain does not link at
	// event {id}: its prev_hash is not the previous event's hash (or, for the
	// oldest event after a trim, the trim anchor's), or its hash is not what
	// its contents hash to. A verification's finding, not a failed request.
	ErrorAuditChainBroken = "AUDIT_CHAIN_BROKEN"
)

// AuditChainBroken is the ErrorAuditChainBroken finding at event id.
func AuditChainBroken(id uint64) *ProductError {
	return NewProductError(ErrorAuditChainBroken, "the audit chain is broken at event "+strconv.FormatUint(id, 10), map[string]any{"id": id})
}
