//go:build linux && dqlite

package app

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// The bodies the material receiver writes with its 404s when it holds no
// copy of a requested file (material_transport_http.go,
// material_transport_batch.go). They are the receiver's answer as every
// release so far writes it, which is why a peer's 404 is told apart by them.
const (
	materialReplicaAbsentBody = "material unavailable"
	materialBatchAbsentBody   = "material batch source unavailable"
)

// errMaterialPeerUnanswered is what every materialPeerUnanswered is: a
// peer that gave no verdict on the bytes it was asked for.
var errMaterialPeerUnanswered = errors.New("material peer gave no verdict")

// peerUnansweredReason says why an authenticated peer gave no verdict.
type peerUnansweredReason string

const (
	// peerHoldsNoCopy: the receiver answered that it holds no copy of a
	// requested file, as a member that has joined and not yet received
	// every file does.
	peerHoldsNoCopy peerUnansweredReason = "holds_no_copy"
	// peerServesNoRoute: the peer does not serve the material route at all,
	// as a member of another release does while releases are mixed during
	// an upgrade.
	peerServesNoRoute peerUnansweredReason = "serves_no_route"
)

// materialPeerUnanswered is an authenticated peer's answer that is no
// verdict on material bytes: it counts as neither a copy nor a refusal
// (docs/adr/0137, decision 7). Callers ask errors.Is(err,
// errMaterialPeerUnanswered); reason is for the log.
type materialPeerUnanswered struct {
	reason peerUnansweredReason
	status int
}

func (e *materialPeerUnanswered) Error() string {
	return fmt.Sprintf("remote material peer gave no verdict: HTTP %d, %s", e.status, e.reason)
}

func (e *materialPeerUnanswered) Is(target error) bool { return target == errMaterialPeerUnanswered }

// materialNotFound reads an authenticated peer's 404 for a material read:
// the receiver's own "holds no copy", or a route the peer does not serve.
// Both are no verdict. It reads at most a short body.
func materialNotFound(response *http.Response) *materialPeerUnanswered {
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 256))
	reason := peerServesNoRoute
	switch strings.TrimSpace(string(raw)) {
	case materialReplicaAbsentBody, materialBatchAbsentBody:
		reason = peerHoldsNoCopy
	}
	return &materialPeerUnanswered{reason: reason, status: response.StatusCode}
}

// peerUnansweredReasonOf is the reason in err, or "" when err is not a
// peer's no-verdict answer.
func peerUnansweredReasonOf(err error) string {
	var unanswered *materialPeerUnanswered
	if errors.As(err, &unanswered) {
		return string(unanswered.reason)
	}
	return ""
}
