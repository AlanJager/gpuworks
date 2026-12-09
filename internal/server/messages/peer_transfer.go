package messages

import "errors"

// Peer transfer observation and outcome codes. PEER_RELAY_BUSY lives with its
// sentinel error in error.go.
const (
	ErrorPeerTransferObservationUnavailable = "PEER_TRANSFER_OBSERVATION_UNAVAILABLE"
	ErrorPeerTransferQueryInvalid           = "PEER_TRANSFER_QUERY_INVALID"
	// ErrorPeerTransferCanceled is carried by transfer_error_code on a canceled ledger row.
	ErrorPeerTransferCanceled = "PEER_TRANSFER_CANCELED"
	// ErrorPeerTransferInterrupted is carried by transfer_error_code on a
	// peer copy whose coordinator ended without recording an outcome (the
	// server stopped, or its leadership term ended), and whose source or
	// target did not reconnect to the server that took the copy over. The
	// row can be retried.
	ErrorPeerTransferInterrupted = "PEER_TRANSFER_INTERRUPTED"
	// ErrorPeerDirectConnectFailed is carried by transfer_error_code on a
	// failed image copy whose source could not connect to the target and that
	// was not relayed; message holds the dial error.
	ErrorPeerDirectConnectFailed = "PEER_DIRECT_CONNECT_FAILED"
	// ErrorPeerSourceDisconnected is carried by transfer_error_code on a peer
	// copy that ended because the source node's session with the server that
	// coordinated it ended while the source was sending (the agent stopped,
	// hung or lost the network); message holds the session error. It also
	// covers the narrow race of a source whose session was gone by the time
	// the send was asked of it, after the copy had checked it online. The row
	// can be retried once the source is back.
	ErrorPeerSourceDisconnected = "PEER_SOURCE_DISCONNECTED"
	// ErrorImageRefetchFailed is carried by transfer_error_code on a present
	// image row whose forced re-fetch failed: the node keeps the image it had,
	// and message holds why the attempt failed.
	ErrorImageRefetchFailed = "IMAGE_REFETCH_FAILED"
)

// PeerSourceDisconnected is the outcome of a peer copy whose source node's
// session ended while it was sending; cause is the session's error.
func PeerSourceDisconnected(cause error) *ProductError {
	return WrapProductError(ErrorPeerSourceDisconnected, cause.Error(), nil, cause)
}

// PeerDirectConnectFailed is the outcome of a peer copy whose source could
// not connect to the target and that was not relayed; dialError is the
// source's dial error.
func PeerDirectConnectFailed(dialError string) *ProductError {
	return NewProductError(ErrorPeerDirectConnectFailed, "direct peer connection failed: "+dialError, map[string]any{"reason": dialError})
}

// PeerTransferFailureCode is the transfer_error_code a failed peer copy
// records for err: the code of the peer transfer outcome err carries, or ""
// for a failure that has none. Only peer transfer outcomes pass: a code an
// agent's refusal carries (STORAGE_REMOUNTING, say) has its own meaning on a
// transfer row and is not recorded from here.
func PeerTransferFailureCode(err error) string {
	var outcome *ProductError
	if !errors.As(err, &outcome) {
		return ""
	}
	switch outcome.Code() {
	case ErrorPeerSourceDisconnected, ErrorPeerDirectConnectFailed:
		return outcome.Code()
	}
	return ""
}
