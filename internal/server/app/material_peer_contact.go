//go:build linux && dqlite

package app

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"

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
	if a == nil || a.store == nil {
		return false
	}
	route, ok := a.store.ClusterSessionRoute()
	if !ok || route.ID == 0 {
		return false
	}
	members, ok := a.store.ConfirmedClusterMembership(processMaterialProofTiming().unconfirmedLimit())
	if !ok {
		return false
	}
	bundle, err := readEnrollmentBundle(a.cfg.DataDir, false)
	if err != nil || bundle == nil {
		return false
	}
	return askPeersForContact(ctx, members, route.ID, func(peer store.ClusterTransportMember) (*http.Client, error) {
		return memberMaterialClient(bundle, peer.EnrollmentOrigin, peer.KeyFingerprint)
	})
}

// askPeersForContact asks each member other than self once, in parallel, and
// reports whether at least len(members)/2 of them gave an HTTP answer.
func askPeersForContact(ctx context.Context, members []store.ClusterTransportMember, self uint64, client func(store.ClusterTransportMember) (*http.Client, error)) bool {
	need := len(members) / 2
	if need == 0 {
		return false
	}
	var answered atomic.Int32
	var asks sync.WaitGroup
	for _, peer := range members {
		if peer.ID == self || peer.EnrollmentOrigin == "" {
			continue
		}
		asks.Go(func() {
			c, err := client(peer)
			if err != nil {
				return
			}
			defer c.CloseIdleConnections()
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, peer.EnrollmentOrigin+materialPeerContactPath, nil)
			if err != nil {
				return
			}
			response, err := c.Do(request)
			if err != nil {
				return
			}
			_ = response.Body.Close()
			answered.Add(1)
		})
	}
	asks.Wait()
	return int(answered.Load()) >= need
}
