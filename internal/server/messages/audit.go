package messages

import "strconv"

// Codes of the audit events (ADR 0104).
const (
	// ErrorAuditChainBroken: the audit events' hash chain does not link at
	// event {id}: its prev_hash is not the previous event's hash (or, for the
	// oldest event after a trim, the trim anchor's), or its hash is not what
	// its contents hash to. A verification's finding, not a failed request.
	ErrorAuditChainBroken = "AUDIT_CHAIN_BROKEN"
	// ErrorAuditActionNotOwned: an extension ({extension}) appended an audit
	// event whose action ({action}) is not one of its own, <extension>.<verb>.
	ErrorAuditActionNotOwned = "AUDIT_ACTION_NOT_OWNED"
	// ErrorRequestAbandoned: the code of a failed audit event of a write
	// whose client closed the connection before the server answered; what
	// the write did is not known to have completed.
	ErrorRequestAbandoned = "REQUEST_ABANDONED"
)

// AuditChainBroken is the ErrorAuditChainBroken finding at event id.
func AuditChainBroken(id uint64) *ProductError {
	return NewProductError(ErrorAuditChainBroken, "the audit chain is broken at event "+strconv.FormatUint(id, 10), map[string]any{"id": id})
}

// AuditActionNotOwned is the ErrorAuditActionNotOwned refusal of action
// appended by extension.
func AuditActionNotOwned(extension, action string) *ProductError {
	return NewProductError(ErrorAuditActionNotOwned, "an extension appends audit events of its own actions only",
		map[string]any{"extension": extension, "action": action})
}

// HostReadCallerRequired is the ErrorHostReadCallerRequired refusal of read.
func HostReadCallerRequired(read string) *ProductError {
	return NewProductError(ErrorHostReadCallerRequired, "this read needs the request the extension serves", map[string]any{"read": read})
}
