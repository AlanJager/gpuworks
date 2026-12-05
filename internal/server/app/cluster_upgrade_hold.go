//go:build linux && dqlite

package app

import (
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// clusterUpgradeHold is what a member knows, beyond its own maintenance
// phase, about a cluster upgrade it is part of (ADR 0109 decision 13). It
// belongs to the member process, not to a business generation: the closed
// gate, the member's forwarder and its proof worker share one. It is memory
// only and decides which code a refusal carries; it never refuses anything
// itself.
//
//   - awaiting: this executable waits for the upgrade to migrate the schema
//     (rule 1), so its material refusals say so to the other members.
//   - blocked: the proof worker's last renewal was held up only by peers
//     that await the upgrade (rule 2).
//   - reopening: this process closed its business for the upgrade and the
//     phase is back to serving, but business has not opened yet (rule 3).
type clusterUpgradeHold struct {
	log *slog.Logger
	now func() time.Time

	mu sync.Mutex
	// awaiting is rule 1's state; closed records that this process closed
	// its business for the upgrade, so that serving starts reopening.
	awaiting, closed bool
	blocked          bool
	// reopenUntil is the end of the reopening; zero when not reopening.
	reopenUntil time.Time
}

func newClusterUpgradeHold(log *slog.Logger) *clusterUpgradeHold {
	if log == nil {
		log = slog.Default()
	}
	return &clusterUpgradeHold{log: log, now: time.Now}
}

// materialAwaitingHeader rides on a material refusal of a member that
// awaits a cluster upgrade. The refusal's label stays receiver-not-started:
// an older sender reads only the label, and a new label would be a verdict
// to it.
const (
	materialAwaitingHeader         = "X-Gpuworks-Material-Awaiting"
	materialAwaitingClusterUpgrade = "cluster-upgrade"
)

// proofRefusalsOfAnUpgrade are the refusals a stalled proof gives: rule 2
// answers them with the upgrade's code while the proof is blocked by the
// upgrade, and rule 3 while the member reopens.
var proofRefusalsOfAnUpgrade = []string{
	refusalProofHeadroom, refusalProofExpired, refusalProofMissing, refusalProofStopped, refusalNoGeneration,
}

// refusalsOfAReopening are the refusals rule 3 answers with the upgrade's
// code besides proofRefusalsOfAnUpgrade: a leader replaced last, or being
// elected, is the expected passage of a reopening.
var refusalsOfAReopening = []string{refusalNoKnownLeader, refusalLeaderUnreachable}

// refusalsThatEndAReopening are the states an operator has to act on: rule 3
// stops answering as an upgrade at once when one appears.
var refusalsThatEndAReopening = []string{
	refusalMemberRevoked, refusalIdentityConflict, refusalProofNotEligible, refusalClockSkew,
	refusalTargetNotCurrent, refusalPeerNotAdmitted,
}

// answersAsUpgrade reports whether a refusal for reason is answered with the
// cluster upgrade's code. Every reason not named above keeps its own code:
// a verdict, an operator's state, a stopping member, a full disk.
func (h *clusterUpgradeHold) answersAsUpgrade(reason string) bool {
	if h == nil {
		return false
	}
	if slices.Contains(refusalsThatEndAReopening, reason) {
		h.endReopening("operator_state", reason)
		return false
	}
	proof := slices.Contains(proofRefusalsOfAnUpgrade, reason)
	if !proof && !slices.Contains(refusalsOfAReopening, reason) {
		return false
	}
	h.mu.Lock()
	blocked := h.blocked
	h.mu.Unlock()
	return (proof && blocked) || h.reopening()
}

// awaitSchema is rule 1 for an executable ahead of the schema or missing an
// extension's migrations.
func (h *clusterUpgradeHold) awaitSchema() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.awaiting, h.closed = true, true
	h.mu.Unlock()
}

// observePhase follows the maintenance phase the member reads at startup.
// upgrading awaits the upgrade (rule 1); serving after this process closed
// for the upgrade reopens for at most window (rule 3); any other phase is
// not an upgrade this member waits for, and its refusals say nothing.
func (h *clusterUpgradeHold) observePhase(phase string, window time.Duration) {
	if h == nil {
		return
	}
	h.mu.Lock()
	switch phase {
	case store.MaintenanceUpgrading:
		h.awaiting, h.closed = true, true
	case store.MaintenanceServing:
		reopen := h.closed
		h.awaiting, h.closed = false, false
		if reopen {
			h.reopenUntil = h.now().Add(window)
		}
		h.mu.Unlock()
		if reopen {
			h.log.Info("cluster upgrade finished; business answers as upgrading until it opens", "within_ms", window.Milliseconds())
		}
		return
	default:
		h.awaiting = false
	}
	h.mu.Unlock()
}

// awaitsUpgrade is rule 1's state.
func (h *clusterUpgradeHold) awaitsUpgrade() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.awaiting
}

// reopening reports rule 3's state; a reopening past its window ends here.
func (h *clusterUpgradeHold) reopening() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	until := h.reopenUntil
	h.mu.Unlock()
	if until.IsZero() {
		return false
	}
	if h.now().Before(until) {
		return true
	}
	h.endReopening("window_passed", "")
	return false
}

// endReopening ends rule 3's state: business opened, a verdict or an
// operator's state appeared, or the window passed.
func (h *clusterUpgradeHold) endReopening(why, reason string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	was := !h.reopenUntil.IsZero()
	h.reopenUntil = time.Time{}
	h.mu.Unlock()
	if was {
		h.log.Info("business no longer answers as upgrading after the cluster upgrade", "why", why, "reason", reason)
	}
}

// isBlocked is rule 2's state.
func (h *clusterUpgradeHold) isBlocked() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.blocked
}

// renewed records what the proof worker made of a renewal: blocked when only
// peers awaiting the upgrade held it up, and a verdict, which also ends a
// reopening. peers is each asked peer's outcome, for the log.
func (h *clusterUpgradeHold) renewed(blocked, verdict bool, peers []renewalPeerOutcome) {
	if h == nil {
		return
	}
	if verdict {
		h.endReopening("verdict", "")
	}
	h.mu.Lock()
	was := h.blocked
	h.blocked = blocked
	h.mu.Unlock()
	switch {
	case blocked && !was:
		h.log.Warn("material proof is blocked by a cluster upgrade: the peers that did not vote await it; business answers as upgrading", "peers", renewalPeersAttr(peers))
	case !blocked && was:
		h.log.Info("material proof is no longer blocked by a cluster upgrade", "verdict", verdict, "peers", renewalPeersAttr(peers))
	}
}

// verdictCloseCauses are the closes that are verdicts on this member: a
// cluster upgrade does not explain them, so they end both rule 2's and rule
// 3's state.
var verdictCloseCauses = []admissionCloseCause{
	closeProofFailed, closeTransportRefused, closeOwnOriginChanged, closeMemberAbsent, closeMaterialProbe,
	closeMaterialStartup, closeMaterialCheck, closeMaterialPass, closeWriterRefused,
}

// verdict ends both states on a verdict that closed admission.
func (h *clusterUpgradeHold) verdict(cause admissionCloseCause) {
	if h == nil {
		return
	}
	h.endReopening("verdict", string(cause))
	h.mu.Lock()
	was := h.blocked
	h.blocked = false
	h.mu.Unlock()
	if was {
		h.log.Info("material proof is no longer blocked by a cluster upgrade", "verdict", string(cause))
	}
}

// answerClusterUpgrade is the answer of a member closed by a cluster
// upgrade: a browser gets the progress page, anything else 503 with the
// upgrade's code. The status is any closed member's, so an entry keeps
// treating it as not ready; the code tells a client why, and that the answer
// will change without its doing anything.
func answerClusterUpgrade(w http.ResponseWriter, r *http.Request, refusals *businessRefusals) {
	w.Header().Set("Cache-Control", "no-store")
	// The page is a refusal like any other answer in the window: an entry
	// or a diagnosis counts it under its code.
	refusals.mark(w, r, refusalClusterUpgrade)
	if wantsUpgradePage(r) {
		serveClusterUpgradePage(w)
		return
	}
	w.Header().Set("Retry-After", "5")
	messages.WriteHTTPError(w, http.StatusServiceUnavailable, messages.NewProductError(api.ErrorClusterUpgradeInProgress,
		"the control-plane cluster is being upgraded; the request was not processed", nil))
}

// refusePublic refuses a request on the public path: as the cluster upgrade
// while the hold says so, otherwise with reason. The member route's own
// answers to the other members keep their codes and do not come here.
func (f *memberForward) refusePublic(w http.ResponseWriter, r *http.Request, reason string) {
	if f.hold.answersAsUpgrade(reason) {
		answerClusterUpgrade(w, r, f.refusals)
		return
	}
	f.refusals.refuse(w, r, reason)
}
