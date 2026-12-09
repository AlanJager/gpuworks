//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// VerifyClusterJoinTransport is a bounded observation, never a membership or
// readiness transition. No durable success marker survives the observed state.
func VerifyClusterJoinTransport(ctx context.Context, cfg Config, target ClusterJoinTarget) error {
	return verifyClusterJoinTransport(ctx, cfg, target, cluster.ProbeMember)
}

func verifyClusterJoinTransport(ctx context.Context, cfg Config, target ClusterJoinTarget, probe func(context.Context, string, string, *identity.Trust, []byte, []byte, identity.TransportPolicy) error) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return withClusterJoinMaterials(ctx, cfg, target, func(dir string, info ClusterJoinInfo, key []byte, material joinMaterialSnapshot) error {
		policy, err := identity.LoadTransportPolicy(filepath.Join(dir, "transport-policy.json"))
		if err != nil {
			return err
		}
		if policy.SourceRevision == 0 || policy.ClusterID != info.ClusterID || policy.CAFingerprint != info.CAFingerprint {
			return errors.New("joining policy requires matching source identity and revision")
		}
		trust, err := identity.NewTrust([]byte(material.Secrets.CACertificatePEM), info.ClusterID, info.CAFingerprint, time.Now())
		if err != nil {
			return err
		}
		client, err := enrollment.NewClient(info.EnrollmentURL, info.ClusterID, info.CAFingerprint, info.Protocol)
		if err != nil {
			return err
		}
		defer client.Close()
		certificate := []byte(material.CertificatePEM)
		source, err := client.FetchTransportPolicy(ctx, certificate, key)
		if err != nil {
			return err
		}
		if source.SourceRevision != policy.SourceRevision || source.ClusterID != policy.ClusterID || source.CAFingerprint != policy.CAFingerprint || !slices.Equal(source.AllowedKeys, policy.AllowedKeys) || !slices.Equal(source.RevokedKeys, policy.RevokedKeys) {
			return errors.New("joining policy differs from current source; receive a fresh policy before verification")
		}
		members, err := client.FetchClusterMembership(ctx, certificate, key)
		if err != nil {
			return err
		}
		if members.SourceRevision != source.SourceRevision {
			return errors.New("membership and authorization source revisions differ")
		}
		if err := probeJoinMembers(ctx, info, members.Members, func(ctx context.Context, member enrollment.ClusterMember) error {
			return probe(ctx, member.Address, member.KeyFingerprint, trust, certificate, key, policy)
		}, slog.Default()); err != nil {
			return err
		}
		finalPolicy, err := client.FetchTransportPolicy(ctx, certificate, key)
		if err != nil {
			return err
		}
		finalMembers, err := client.FetchClusterMembership(ctx, certificate, key)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(source, finalPolicy) || !reflect.DeepEqual(members, finalMembers) {
			return errors.New("cluster authorization or membership changed during transport verification")
		}
		return ctx.Err()
	})
}

func shouldProbeJoinMember(info ClusterJoinInfo, member enrollment.ClusterMember) (bool, error) {
	if member.Address == info.Address || member.KeyFingerprint == info.KeyFingerprint {
		if member.Address != info.Address || member.KeyFingerprint != info.KeyFingerprint {
			return false, errors.New("source membership conflicts with the persisted joining member identity")
		}
		return false, nil
	}
	return true, nil
}

// probeJoinMembers authenticates the members a join will talk to. Every
// member that answers must accept this member's identity; a refusal or a
// key that differs ends the join. A member that does not answer at all (its
// connection refused, reset or timed out) is tolerated, as a member that is
// down must not stop a replacement from joining, as long as a majority of
// the voters answered: without one the database could not admit this
// member either (docs/adr/0137, decision 8). This member's own entry, on a
// retried join, is not probed and does not count.
func probeJoinMembers(ctx context.Context, info ClusterJoinInfo, members []enrollment.ClusterMember, probe func(context.Context, enrollment.ClusterMember) error, log *slog.Logger) error {
	voters, answered := 0, 0
	var unanswered []error
	for _, member := range members {
		if err := ctx.Err(); err != nil {
			return err
		}
		if member.Role == "voter" {
			voters++
		}
		probeMember, err := shouldProbeJoinMember(info, member)
		if err != nil {
			return err
		}
		if !probeMember {
			// A restarted join command runs before its own database listener.
			// The source must name this exact persisted member identity;
			// probing our offline address would make retry impossible.
			continue
		}
		err = probe(ctx, member)
		if cerr := ctx.Err(); cerr != nil {
			return errors.Join(cerr, err)
		}
		if err == nil {
			if member.Role == "voter" {
				answered++
			}
			continue
		}
		if !joinProbeUnanswered(err) {
			return err
		}
		if log != nil {
			log.Warn("a cluster member did not answer the join's transport probe; the join goes on without it",
				"member", member.ID, "address", member.Address, "role", member.Role, "err", err)
		}
		unanswered = append(unanswered, fmt.Errorf("member %d at %s: %w", member.ID, member.Address, err))
	}
	if need := voters/2 + 1; answered < need {
		return fmt.Errorf("only %d of %d voters answered the transport probe, %d needed: %w", answered, voters, need, errors.Join(unanswered...))
	}
	return nil
}

// joinProbeUnanswered reports a probe that reached no member: the connection
// was refused, reset, cut or timed out. A certificate, key or protocol
// finding is an answer.
func joinProbeUnanswered(err error) bool {
	return store.Causes(err, store.CauseLostConnection|store.CauseDeadline|store.CauseEOF|store.CauseUnexpectedEOF) != 0
}
