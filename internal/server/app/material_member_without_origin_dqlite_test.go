//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-453 review: an invitation need not carry the new member's HTTPS
// origin, and the member registers its own once it has joined. Until then a
// pass failed on it with an error nothing classified and closed every
// serving source. A live member without an origin is now skipped and named
// as silent, like an unreachable one, without closing the source; the pass
// after its registration delivers to it (ADR 0095 decision 16). The probe
// and the restart self-check, which ask every member, do not close either.
// Three real voters; the leader is the source.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags dqlite,nosqlite3 -count=1 -run '^TestNativeAMemberWithoutAnOriginYetIsSkippedUntilItRegistersOne$' ./internal/server/app
func TestNativeAMemberWithoutAnOriginYetIsSkippedUntilItRegistersOne(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	pass := func(i int, log *slog.Logger) error {
		return replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], "", true, log)
	}
	for i := range f.bundles {
		var err error
		// Setup only: on a loaded machine a peer may answer that the
		// manifest changed while it checked; the next pass completes it.
		for range 3 {
			if err = pass(i, enrollmentNativeLog()); err == nil {
				break
			}
		}
		if err != nil {
			t.Fatalf("initial publication of member %d: %v", i, err)
		}
	}
	lead := f.leaderIndex(t, ctx)
	late := (lead + 1) % 3
	source, bundle, sourceID, sourceKey := f.stores[lead], f.bundles[lead], f.databases[lead].ID, f.keys[lead]
	lateID := f.databases[late].ID
	expected := store.ClusterIdentity{ClusterID: bundle.info.ClusterID, CAFingerprint: bundle.info.CAFingerprint, Protocol: bundle.info.Protocol}
	membersNow := func() []store.ClusterTransportMember {
		t.Helper()
		_, members, err := source.GrantClusterMembership(ctx, expected, sourceKey)
		if err != nil {
			t.Fatal(err)
		}
		return members
	}
	originOf := func(members []store.ClusterTransportMember) string {
		for _, member := range members {
			if member.ID == lateID {
				return member.EnrollmentOrigin
			}
		}
		t.Fatalf("member %d is not in %+v", lateID, members)
		return ""
	}
	origin := originOf(membersNow())
	if origin == "" {
		t.Fatal("the fixture's member has no origin to begin with")
	}
	published, err := source.MaterialManifestBySource(ctx, int64(sourceID))
	if err != nil {
		t.Fatal(err)
	}
	// The member is admitted as a claim of an invitation without an origin
	// leaves it, and holds no copy of the source's manifest.
	if err := source.DB().Model(&store.ClusterAdmission{}).Where("key_fingerprint = ?", f.keys[late]).Update("enrollment_origin", "").Error; err != nil {
		t.Fatal(err)
	}
	if err := source.DB().Where("digest = ? AND member_id = ?", published.Digest, int64(lateID)).Delete(&store.MaterialRemoteReceipt{}).Error; err != nil {
		t.Fatal(err)
	}
	members := membersNow()
	if originOf(members) != "" {
		t.Fatalf("member %d still has an origin in %+v", lateID, members)
	}
	delivered := func() bool {
		t.Helper()
		pointer, err := source.MaterialManifestBySource(ctx, int64(sourceID))
		if err != nil {
			t.Fatal(err)
		}
		held, err := source.HasMaterialRemoteReceipt(ctx, pointer.Digest, lateID, pointer.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		return held
	}

	var logged bytes.Buffer
	if err := pass(lead, slog.New(slog.NewTextHandler(&logged, nil))); err != nil {
		t.Fatalf("a pass beside a member without an origin: %v (closes=%v)", err, materialReplicationFailureInvalidates(err))
	}
	if !strings.Contains(logged.String(), "has no HTTPS origin yet") || !strings.Contains(logged.String(), fmt.Sprintf("member=%d", lateID)) {
		t.Fatalf("the pass did not name member %d as silent:\n%s", lateID, logged.String())
	}
	if delivered() {
		t.Fatal("a receipt for a member that has no origin")
	}
	probeErr := probePublishedMaterialManifest(ctx, source, bundle, sourceID, sourceKey, expected, members)
	if probeErr == nil || materialReplicationFailureInvalidates(probeErr) {
		t.Fatalf("the probe beside a member without an origin: %v (outcome %q)", probeErr, materialPassOutcomeOf(probeErr))
	}
	if _, restartErr := checkMaterialReplicationRestart(ctx, bundle.dataDir, source, bundle, sourceID, sourceKey, expected, members); restartErr == nil || materialReplicationFailureInvalidates(restartErr) {
		t.Fatalf("the restart check beside a member without an origin: %v (outcome %q)", restartErr, materialPassOutcomeOf(restartErr))
	}

	if err := source.SetClusterEnrollmentOriginForVerifiedKey(ctx, expected, f.keys[late], origin); err != nil {
		t.Fatal(err)
	}
	if err := pass(lead, enrollmentNativeLog()); err != nil {
		t.Fatalf("the pass after the member registered its origin: %v", err)
	}
	if !delivered() {
		t.Fatal("the pass after the member registered its origin did not deliver to it")
	}
}
