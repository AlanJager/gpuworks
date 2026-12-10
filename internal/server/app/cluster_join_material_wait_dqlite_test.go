//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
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
			stopAt(proofStageManifestCount, nil, nil), // the second member: the seed has published nothing yet
			stopAt(proofStageReceivedManifest, notReceived, nil),
			stopAt(proofStageClosingGrant, nil, context.DeadlineExceeded), // a member joined meanwhile: no answer
			stopAt(proofStageMembershipTooSmall, nil, nil),
			ready)
		got, err := awaitJoinedMaterialsWith(context.Background(), check)
		if !got || err != nil || *calls != 5 {
			t.Fatalf("ready=%v err=%v after %d checks, want ready after 5", got, err, *calls)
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
			{"manifests that cannot be counted", stopAt(proofStageManifestCount, errors.New("count failed"), nil), "manifest_count"},
			{"a grant the cluster refuses while not serving", stopAt(proofStageMembershipGrant, store.ErrMaintenanceNotServing, nil), "membership_grant"},
			{"a grant failure nothing classifies", stopAt(proofStageMembershipGrant, errors.New("grant failed"), nil), "membership_grant"},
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

	t.Run("a step that names no source fails without one", func(t *testing.T) {
		for _, tc := range []struct {
			check func(context.Context) (bool, error)
			stage string
		}{
			{stopAt(proofStageManifestCount, nil, nil), "manifest_count"},
			{stopAt(proofStageMembershipTooSmall, nil, nil), "membership_too_small"},
			{stopAt(proofStagePointers, nil, nil), "pointers"},
			{stopAt("", nil, context.DeadlineExceeded), "no_answer"},
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			check, calls := script(tc.check)
			got, err := awaitJoinedMaterialsWith(ctx, check)
			cancel()
			gotCode, params := code(err)
			if _, named := params["source"]; got || *calls < 2 || gotCode != messages.ErrorClusterJoinMaterialsCheckPending || params["stage"] != tc.stage || named {
				t.Errorf("%s: ready=%v after %d checks, %s %v (%v)", tc.stage, got, *calls, gotCode, params, err)
			}
		}
	})
}

// GWKS-453 review: the received-manifest step is recorded by the recording
// verifier the proof calls, before the proof's own record of the step, and
// the recorder keeps the first. That record dropped the source, so a join
// that waited for a source's material named member 0. The join here waits
// on the production verifier against a store that never received the
// manifest of source 11.
func TestAJoinWaitingForAManifestNamesItsSource(t *testing.T) {
	saved := joinMaterialRetry
	joinMaterialRetry = time.Millisecond
	t.Cleanup(func() { joinMaterialRetry = saved })
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "proof.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	replicaRoot := filepath.Join(root, "material-replicas")
	if err := os.Mkdir(replicaRoot, 0700); err != nil {
		t.Fatal(err)
	}
	receiver, err := newMaterialReceiver(replicaRoot, 7)
	if err != nil {
		t.Fatal(err)
	}
	expected := store.ClusterIdentity{ClusterID: strings.Repeat("a", 32)}
	pointer := store.MaterialManifestRecord{SourceMemberID: 11, ClusterID: expected.ClusterID, SourceKey: strings.Repeat("b", 64), Digest: materialTestDigest([]byte("a manifest this member never received")), Bytes: 64}
	check := func(ctx context.Context) (bool, error) {
		if _, err := verifyCandidateReceivedMaterialManifestBytes(ctx, st, receiver, expected, pointer); err != nil {
			// As the proof: a step that waits for replication is "not ready".
			return false, nil
		}
		return true, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	got, err := awaitJoinedMaterialsWith(ctx, check)
	var product *messages.ProductError
	if got || !errors.As(err, &product) || product.Code() != messages.ErrorClusterJoinMaterialsPending ||
		product.Params()["stage"] != "received_manifest" || product.Params()["source"] != uint64(11) {
		t.Fatalf("ready=%v, %v", got, err)
	}
}

// GWKS-453: the third member's join stopped at received_manifest while its
// inviting member was still sending it files: a file's bytes had arrived
// and its index row, which the receiver writes after the bytes, had not.
// The check answered with an error the join took for a verdict. The join
// now waits for the row, through the production verifier: here the row is
// written on the third check, as a transfer finishing.
func TestAJoinWaitsForAFileWhoseIndexRowIsStillOnItsWay(t *testing.T) {
	saved := joinMaterialRetry
	joinMaterialRetry = time.Millisecond
	t.Cleanup(func() { joinMaterialRetry = saved })
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "proof.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	body := []byte("private master material")
	master := filepath.Join(root, "master.key")
	if err := os.WriteFile(master, body, 0600); err != nil {
		t.Fatal(err)
	}
	replicaRoot := filepath.Join(root, "material-replicas")
	if err := os.Mkdir(replicaRoot, 0700); err != nil {
		t.Fatal(err)
	}
	receiver, err := newMaterialReceiver(replicaRoot, 7)
	if err != nil {
		t.Fatal(err)
	}
	expected := store.ClusterIdentity{ClusterID: strings.Repeat("a", 32)}
	key := strings.Repeat("b", 64)
	digest := materialTestDigest(body)
	raw, err := buildMaterialManifest(root, MaterialInventory{Classes: slices.Clone(requiredMaterialClasses), Files: []MaterialFile{{Class: MaterialMasterSecret, Path: master, SHA256: digest}}}, map[string]string{digest: master}, expected, 11, key)
	if err != nil {
		t.Fatal(err)
	}
	// Both arrive; only the manifest's row is written so far.
	for _, data := range [][]byte{body, raw} {
		if _, err := receiver.receive(t.Context(), materialTestDigest(data), bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}
	record := func(data []byte) {
		t.Helper()
		sum := materialTestDigest(data)
		if err := st.RecordLocalMaterialReplicaReference(t.Context(), sum, receiver.memberID, filepath.Join(replicaRoot, sum[:2], sum)); err != nil {
			t.Fatal(err)
		}
	}
	record(raw)
	pointer := store.MaterialManifestRecord{SourceMemberID: 11, ClusterID: expected.ClusterID, SourceKey: key, Digest: materialTestDigest(raw), Bytes: int64(len(raw))}
	calls := 0
	check := func(ctx context.Context) (bool, error) {
		calls++
		if calls == 3 {
			record(body)
		}
		if _, err := verifyCandidateReceivedMaterialManifestBytes(ctx, st, receiver, expected, pointer); err != nil {
			return false, nil // as the proof: "not ready"
		}
		return true, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if got, err := awaitJoinedMaterialsWith(ctx, check); !got || err != nil || calls != 3 {
		t.Fatalf("ready=%v err=%v after %d checks, want ready after 3", got, err, calls)
	}
}

// GWKS-453: the fourth-member served test's third join stopped at
// membership_grant when the seed stepped down under the grant. dqlite
// interrupted the statement, the check returned not ready with no error,
// and the join's wait took that for a verdict. The wait now follows the
// grant's own answer policy, store.GrantUndecided. Each check here fails
// the grant as the proof does: it records the step and returns what
// materialProofFailure makes of the cause.
func TestAJoinWaitsThroughAGrantTheDatabaseDidNotAnswer(t *testing.T) {
	saved := joinMaterialRetry
	joinMaterialRetry = time.Millisecond
	t.Cleanup(func() { joinMaterialRetry = saved })
	const key = "joining-member-key"
	grantFails := func(cause error) func(context.Context) (bool, error) {
		return func(ctx context.Context) (bool, error) {
			recordCandidateProofStage(ctx, proofStageMembershipGrant, cause)
			return materialProofFailure(ctx, key, cause)
		}
	}
	script := func(steps ...func(context.Context) (bool, error)) (func(context.Context) (bool, error), *int) {
		calls := 0
		return func(ctx context.Context) (bool, error) {
			step := steps[min(calls, len(steps)-1)]
			calls++
			return step(ctx)
		}, &calls
	}
	ready := func(context.Context) (bool, error) { return true, nil }

	for _, tc := range []struct {
		name  string
		cause error
	}{
		// SQLITE_INTERRUPT: the leader stepped down under the statement.
		{"an interrupted grant", dqlitedriver.Error{Code: 9, Message: "interrupted"}},
		{"a busy writer", dqlitedriver.Error{Code: dqlitedriver.ErrBusy, Message: "database is locked"}},
	} {
		t.Run(tc.name+" keeps the join waiting until it completes", func(t *testing.T) {
			check, calls := script(grantFails(tc.cause), grantFails(tc.cause), ready)
			got, err := awaitJoinedMaterialsWith(t.Context(), check)
			if !got || err != nil || *calls != 3 {
				t.Fatalf("ready=%v err=%v after %d checks, want ready after 3", got, err, *calls)
			}
		})
	}

	t.Run("a refusal of this member ends the join at once", func(t *testing.T) {
		refusal := &store.ClusterAdmissionRefusal{Key: key}
		check, calls := script(grantFails(refusal), ready)
		got, err := awaitJoinedMaterialsWith(t.Context(), check)
		var product *messages.ProductError
		if got || *calls != 1 || !errors.As(err, &product) || product.Code() != messages.ErrorClusterJoinMaterialsNotReady ||
			product.Params()["stage"] != "membership_grant" || !errors.Is(err, store.ErrClusterAdmissionRejected) {
			t.Fatalf("ready=%v after %d checks, %v", got, *calls, err)
		}
	})
}
