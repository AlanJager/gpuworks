//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// GWKS-453: a joined member checked its material once, right after it saw
// its membership. Material of a source other than the inviting member comes
// in that source's next full replication, so the check found it missing and
// the join reported success with its material not ready. The join now checks
// again while the check only waits for replication, ends at once on any
// other answer, and fails with the step and the source when its deadline
// passes first (ADR 0095 decision 17).
func TestAJoinWaitsForMaterialStillOnItsWay(t *testing.T) {
	saved := joinMaterialRetry
	joinMaterialRetry = time.Millisecond
	t.Cleanup(func() { joinMaterialRetry = saved })

	notReceived := &materialOfSource{source: 7, err: fmt.Errorf("%w: material abc has no index row", errMaterialNeverReceived)}
	stopAt := func(stage candidateProofFailureStage, cause error, result error) func(context.Context) (bool, error) {
		return func(ctx context.Context) (bool, error) {
			recordCandidateProofStage(ctx, stage, cause)
			return false, result
		}
	}
	ready := func(context.Context) (bool, error) { return true, nil }
	script := func(steps ...func(context.Context) (bool, error)) (func(context.Context) (bool, error), *int) {
		calls := 0
		return func(ctx context.Context) (bool, error) {
			step := steps[min(calls, len(steps)-1)]
			calls++
			return step(ctx)
		}, &calls
	}
	code := func(err error) (string, map[string]any) {
		var product *messages.ProductError
		if !errors.As(err, &product) {
			return "", nil
		}
		return product.Code(), product.Params()
	}

	t.Run("material that arrives finishes the join", func(t *testing.T) {
		check, calls := script(
			stopAt(proofStageReceivedManifest, notReceived, nil),
			stopAt(proofStageClosingGrant, nil, context.DeadlineExceeded), // a member joined meanwhile: no answer
			stopAt(proofStageMembershipTooSmall, nil, nil),
			ready)
		got, err := awaitJoinedMaterialsWith(context.Background(), check)
		if !got || err != nil || *calls != 4 {
			t.Fatalf("ready=%v err=%v after %d checks, want ready after 4", got, err, *calls)
		}
	})

	t.Run("an answer ends the join at once with its step", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			check func(context.Context) (bool, error)
			stage string
		}{
			{"bytes that differ", stopAt(proofStageReceivedManifest, &materialOfSource{source: 7, err: errors.New("material differs from its record")}, nil), "received_manifest"},
			{"installed paths", stopAt(proofStageInstalledPaths, errors.New("source material consumer paths disagree on bytes"), nil), "installed_paths"},
			{"not a member", stopAt(proofStageSelfNotMember, nil, nil), "self_not_member"},
			{"an error nothing classifies", stopAt(proofStageJoinedStore, errors.New("unclassified"), errors.New("unclassified")), "joined_store"},
		} {
			check, calls := script(tc.check, ready)
			got, err := awaitJoinedMaterialsWith(context.Background(), check)
			gotCode, params := code(err)
			if got || *calls != 1 || gotCode != messages.ErrorClusterJoinMaterialsNotReady || params["stage"] != tc.stage {
				t.Errorf("%s: ready=%v after %d checks, %s %v (%v)", tc.name, got, *calls, gotCode, params, err)
			}
		}
	})

	t.Run("a deadline that passes first fails the join", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		check, calls := script(stopAt(proofStageReceivedManifest, notReceived, nil))
		got, err := awaitJoinedMaterialsWith(ctx, check)
		gotCode, params := code(err)
		if got || *calls < 2 || gotCode != messages.ErrorClusterJoinMaterialsPending ||
			params["stage"] != "received_manifest" || params["source"] != uint64(7) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ready=%v after %d checks, %s %v (%v)", got, *calls, gotCode, params, err)
		}
	})
}
