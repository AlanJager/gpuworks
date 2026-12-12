//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// joinMaterialRetry is how long a join waits before it checks its material
// again while material is still on its way.
var joinMaterialRetry = 2 * time.Second

// materialOfSource names the source member whose material a proof step was
// checking when it failed.
type materialOfSource struct {
	source uint64
	err    error
}

func (e *materialOfSource) Error() string {
	return fmt.Sprintf("material of member %d: %v", e.source, e.err)
}

func (e *materialOfSource) Unwrap() error { return e.err }

// awaitJoinedMaterials checks a joined member's material until it is ready.
// The join receives the material of the member that invited it; any other
// member that publishes material sends its own in its next full replication,
// which starts when it sees the new member. Until then the check stops at a
// step that only waits for that replication, and the join checks again
// within its deadline. Any other answer ends the join at once with the step
// it stopped at, and a join whose deadline passes while material is still on
// its way fails with the step and the source it waited for: a finished join
// has its material (ADR 0095 decision 17).
func awaitJoinedMaterials(ctx context.Context, session *ClusterRaftSession, cfg Config) (bool, error) {
	// One store for every check: it borrows the session's database, so it is
	// opened once and never closed here (closing would close the session's
	// pools).
	var st *store.Store
	return awaitJoinedMaterialsWith(ctx, func(ctx context.Context) (bool, error) {
		if st == nil {
			opened, ready, err := openJoinedMaterialStore(ctx, session)
			if opened == nil {
				return ready, err
			}
			st = opened
		}
		return checkJoinedMaterialReadiness(ctx, st, session, cfg)
	})
}

func awaitJoinedMaterialsWith(ctx context.Context, check func(context.Context) (bool, error)) (bool, error) {
	began := time.Now()
	var waitingFor joinMaterialWait
	for {
		recorder := &candidateProofRecorder{}
		ready, err := check(context.WithValue(ctx, candidateProofMetricsKey{}, recorder))
		if err == nil && ready {
			return true, nil
		}
		stage, cause := recorder.failure()
		wait := joinMaterialWait{stage: stage, source: materialSourceOf(cause)}
		if ctxErr := ctx.Err(); ctxErr != nil {
			// The check the deadline cut short names no step of its own.
			if waitingFor == (joinMaterialWait{}) {
				waitingFor = wait
			}
			return false, waitingFor.ranOut(time.Since(began), errors.Join(err, ctxErr))
		}
		if !joinMaterialsPending(stage, cause, err) {
			slog.Default().Warn("cluster join material check stopped", "stage", wait.stageID(), "source_member", wait.source, "err", errors.Join(err, cause))
			return false, wait.notReady(errors.Join(err, cause))
		}
		if wait != waitingFor {
			slog.Default().Info("cluster join waits for material", "stage", wait.stageID(), "source_member", wait.source)
		}
		waitingFor = wait
		timer := time.NewTimer(joinMaterialRetry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, waitingFor.ranOut(time.Since(began), ctx.Err())
		case <-timer.C:
		}
	}
}

// joinMaterialWait is the step a join's material check stopped at and the
// source member it was checking, 0 when the step names none.
type joinMaterialWait struct {
	stage  candidateProofFailureStage
	source uint64
}

// stageID is the step's id; an interruption that named no step is no_answer.
func (w joinMaterialWait) stageID() string {
	if w.stage == "" {
		return "no_answer"
	}
	return string(w.stage)
}

// ranOut is the failure of a join whose deadline passed while it waited:
// for a named source's material, or at a step that names no source (too few
// members seen, nothing published yet, no answer).
func (w joinMaterialWait) ranOut(waited time.Duration, cause error) error {
	if w.source == 0 {
		return messages.WrapProductError(messages.ErrorClusterJoinMaterialsCheckPending,
			fmt.Sprintf("the join ran out of time after %s while its material check still waited at %s", waited.Round(time.Second), w.stageID()),
			map[string]any{"stage": w.stageID(), "waited_s": int64(waited.Seconds())}, cause)
	}
	return messages.WrapProductError(messages.ErrorClusterJoinMaterialsPending,
		fmt.Sprintf("the join ran out of time after %s while material of member %d had not arrived (%s)", waited.Round(time.Second), w.source, w.stageID()),
		map[string]any{"stage": w.stageID(), "source": w.source, "waited_s": int64(waited.Seconds())}, cause)
}

// notReady is the failure of a check that answered; the log line before it
// names the source, when the step has one.
func (w joinMaterialWait) notReady(cause error) error {
	return messages.WrapProductError(messages.ErrorClusterJoinMaterialsNotReady,
		fmt.Sprintf("the joined member's material check stopped at %s", w.stageID()),
		map[string]any{"stage": w.stageID()}, cause)
}

// joinMaterialsPending reports a check that only waits for replication: no
// answer (a lost leader, a member list or a publication that changed while
// it ran), material of a source this member has never received or is still
// receiving (a file's bytes in place before its index row), fewer than two
// members seen yet, a membership grant (the proof's opening or closing one)
// the database did not answer or that refused another member's key, no
// source that has published: no manifest in the cluster at all, as when the
// second member joins a seed that publishes only once it has another
// member, or none of the members' pointers; or replicated consumer paths
// that have not been materialized on disk yet. Everything else, including a
// step nothing classifies, is an answer.
func joinMaterialsPending(stage candidateProofFailureStage, cause, err error) bool {
	if err != nil {
		return store.ProofUnanswered.Unanswered(err)
	}
	switch stage {
	case proofStageReceivedManifest, proofStageRecheckReceivedManifest:
		return errors.Is(cause, errMaterialNeverReceived) || errors.Is(cause, errMaterialIndexPending)
	case proofStageMembershipTooSmall:
		return true
	case proofStageMembershipGrant, proofStageClosingGrant:
		// The grant's own answer policy: a leader that changed or could not
		// be reached under it, or a failure response, which a statement
		// interrupted by a leadership change arrives as, says nothing about
		// this member. A refusal of the member returns as err above, so a
		// refusal here is of another member's key: a source removed or
		// replaced between the read of the keys and either grant, a member
		// list that changed during the check. The closing grant repeats the
		// opening one over the same keys after the byte checks, so the same
		// holds for it; it also stops with no cause when it succeeded and
		// found a known member changed, which is that same list change.
		return refusesOnlyAnotherMember(cause) || store.GrantUndecided.Unanswered(cause) ||
			(stage == proofStageClosingGrant && cause == nil)
	case proofStageManifestCount, proofStagePointers:
		return cause == nil
	case proofStageInstalledPaths:
		return materialNotInstalled(cause)
	}
	return false
}

// refusesOnlyAnotherMember reports a grant failure that is the refusal of a
// named member key and carries no other verdict: not the cluster out of
// service, not a phase change, not a cancellation, not an identity conflict
// (which is always this member's). thisMembersVerdict lets only a refusal of
// another member's key out without an error, so the key named here is not
// this member's.
func refusesOnlyAnotherMember(cause error) bool {
	var refusal *store.ClusterAdmissionRefusal
	if !errors.As(cause, &refusal) || refusal.Key == "" {
		return false
	}
	return store.Causes(cause, store.CauseCanceled|store.CauseClusterNotServing|store.CausePhaseChanged|store.CauseIdentityConflict) == 0
}

func materialSourceOf(err error) uint64 {
	var of *materialOfSource
	if errors.As(err, &of) {
		return of.source
	}
	return 0
}
