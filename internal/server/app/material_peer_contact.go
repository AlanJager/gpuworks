//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// The carry-over of an unanswered renewal holds only while the peers still
// answer this member (ADR 0109 decision 11). A stall of the shared storage
// leaves every member's renewal unanswered, but their listeners still answer
// HTTP; a member cut off from its peers gets no answer from any of them.

// materialPeerContactPath is what the contact check asks. Its answer does not
// matter: any HTTP answer is an answer, including a 404 from a peer whose
// build serves nothing there.
const materialPeerContactPath = materialReplicaPath

// peersAnswer asks every peer of the last confirmed member list, on its
// enrollment listener with this member's identity (the listener the proof's
// peer quorum reads material from), and reports whether at least half of the
// members other than this one answered: with this member, a majority. ctx
// bounds the whole check.
func (a *App) peersAnswer(ctx context.Context) bool {
	if a == nil {
		return false
	}
	return peersAnswerFor(ctx, a.store, func() (*enrollmentBundle, error) {
		return readEnrollmentBundle(a.cfg.DataDir, false)
	}, a.log)
}

// peersAnswerFor is peersAnswer for a store and this member's enrollment
// identity. A check that does not find a majority logs why, with a stable
// reason: what it could not ask, or each peer that did not answer.
func peersAnswerFor(ctx context.Context, st *store.Store, loadIdentity func() (*enrollmentBundle, error), log *slog.Logger) bool {
	unanswered := func(reason string, args ...any) bool {
		if log != nil {
			log.Warn("cluster peers did not answer this member", append([]any{"reason", reason}, args...)...)
		}
		return false
	}
	if st == nil {
		return unanswered("store_unavailable")
	}
	route, ok := st.ClusterSessionRoute()
	if !ok || route.ID == 0 {
		return unanswered("member_identity_unknown")
	}
	members, ok := st.ConfirmedClusterMembership(processMaterialProofTiming().unconfirmedLimit())
	if !ok {
		return unanswered("membership_unconfirmed")
	}
	bundle, err := loadIdentity()
	if err == nil && bundle == nil {
		err = errors.New("no enrollment identity")
	}
	if err != nil {
		return unanswered("enrollment_identity_unavailable", "error", err)
	}
	answered, failures := askPeersForContact(ctx, members, route.ID, func(peer store.ClusterTransportMember) (*http.Client, error) {
		return memberMaterialClient(bundle, peer.EnrollmentOrigin, peer.KeyFingerprint)
	})
	if !answered {
		return unanswered("peers_silent", "members", len(members), "failures", failures)
	}
	return true
}

// askPeersForContact asks each member other than self once, in parallel, and
// reports whether at least len(members)/2 of them gave an HTTP answer, and
// for each peer that did not, its ID, origin and error.
func askPeersForContact(ctx context.Context, members []store.ClusterTransportMember, self uint64, client func(store.ClusterTransportMember) (*http.Client, error)) (bool, []string) {
	need := len(members) / 2
	if need == 0 {
		return false, []string{"no peer to ask"}
	}
	var mu sync.Mutex
	answered := 0
	var failures []string
	var asks sync.WaitGroup
	for _, peer := range members {
		if peer.ID == self {
			continue
		}
		asks.Go(func() {
			err := askPeer(ctx, peer, client)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failures = append(failures, fmt.Sprintf("member %d at %q: %v", peer.ID, peer.EnrollmentOrigin, err))
				return
			}
			answered++
		})
	}
	asks.Wait()
	return answered >= need, failures
}

// askPeer returns nil when the peer gave any HTTP answer.
func askPeer(ctx context.Context, peer store.ClusterTransportMember, client func(store.ClusterTransportMember) (*http.Client, error)) error {
	if peer.EnrollmentOrigin == "" {
		return errors.New("no enrollment origin")
	}
	c, err := client(peer)
	if err != nil {
		return fmt.Errorf("client: %w", err)
	}
	defer c.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, peer.EnrollmentOrigin+materialPeerContactPath, nil)
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	response, err := c.Do(request)
	if err != nil {
		return err
	}
	_ = response.Body.Close()
	return nil
}
