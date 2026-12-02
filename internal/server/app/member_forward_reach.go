//go:build linux && dqlite

package app

import (
	"context"
	"net/http"
	"net/http/httputil"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// A member that does not lead is ready only while it can hand business to
// the leader (docs/adr/0106-follower-readiness-follows-the-forward-path.md).
// It asks the leader's member route on an interval, on the same transport
// its forwarded requests use, and keeps the verdict in one atomic value:
// readiness and business read that, so no request waits for the network.

// memberReachPath is the probe: the member reached answers 204 when it leads,
// and 503 with refusal not_the_leader when it does not.
const memberReachPath = memberRoutePrefix + "reach"

const (
	// memberReachInterval is how often a member that does not lead probes the
	// leader's route, and memberReachTimeout how long one probe may take;
	// both are stretched on a tier that elects later.
	memberReachInterval = 2 * time.Second
	memberReachTimeout  = 2 * time.Second
	// memberReachFailuresDown consecutive failed probes to the same leader
	// make its route down; one success makes it up again.
	memberReachFailuresDown = 2
)

// memberReach is the verdict on the route to one leader. A leader with no
// verdict yet counts as reachable: a new leader is probed at once, and an
// election does not by itself take a member out of readiness.
type memberReach struct {
	leader   uint64
	failures int
	down     bool
}

// leaderUnreachable reports that the route to leader is judged down.
func (f *memberForward) leaderUnreachable(leader uint64) bool {
	reach := f.reach.Load()
	return reach != nil && reach.leader == leader && reach.down
}

// refuseUnreachableLeader answers a request on the public listener at once
// when this member does not lead and its route to the leader is down: a
// readiness probe and business both get 503 leader_unreachable. Without a
// known leader it does nothing; business is refused further on and
// readiness stays as it is (an election takes every member's leader away).
func (f *memberForward) refuseUnreachableLeader(w http.ResponseWriter, r *http.Request) bool {
	if !f.routed() {
		return false
	}
	leader, known := f.observedLeader()
	if !known || leader == f.memberID() || !f.leaderUnreachable(leader) {
		return false
	}
	f.refusals.refuse(w, r, refusalLeaderUnreachable)
	return true
}

// serveReach is the leader's end of the probe, after the peer's admission.
func (f *memberForward) serveReach(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if leader, known := f.observedLeader(); known && leader == f.memberID() {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Not counted as a refusal: no business was asked for.
	w.Header().Set(businessRefusalHeader, refusalNotTheLeader)
	http.Error(w, "member does not lead", http.StatusServiceUnavailable)
}

// probeLeaderRoute keeps the verdict on the route to the observed leader
// current until ctx ends.
func (f *memberForward) probeLeaderRoute(ctx context.Context) {
	interval := cluster.ProcessStorageTier().Stretch(memberReachInterval)
	ticker := time.NewTicker(memberLeaderObserveInterval)
	defer ticker.Stop()
	var probed uint64
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		leader, known := f.observedLeader()
		if !known || leader == f.memberID() {
			// Nothing to forward to, or this member serves business itself.
			f.reach.Store(nil)
			probed = 0
			continue
		}
		// A new leader is probed at once, the same one on the interval.
		if leader == probed && time.Since(last) < interval {
			continue
		}
		probed, last = leader, time.Now()
		f.probeLeaderOnce(ctx, leader)
	}
}

// probeLeaderOnce asks leader's route once and records the verdict.
func (f *memberForward) probeLeaderOnce(ctx context.Context, leader uint64) {
	proxy := f.proxyTo(leader)
	f.mu.Lock()
	address := f.routes[leader]
	f.mu.Unlock()
	reached, answered := false, true
	if proxy != nil {
		reached, answered = f.askReach(ctx, proxy, address)
	}
	if ctx.Err() != nil || !answered {
		return
	}
	previous := f.reach.Load()
	next := &memberReach{leader: leader}
	if previous != nil && previous.leader == leader {
		*next = *previous
	}
	if reached {
		next.failures, next.down = 0, false
	} else {
		next.failures++
		next.down = next.failures >= memberReachFailuresDown
		if proxy != nil {
			// Business must not land on a connection the route no longer
			// carries. Requests in flight keep theirs.
			if transport, ok := proxy.Transport.(*http.Transport); ok {
				transport.CloseIdleConnections()
			}
		}
	}
	f.reach.Store(next)
	wasDown := previous != nil && previous.leader == leader && previous.down
	dropped := 0
	if next.down && !wasDown && f.agents != nil {
		// The agents this member relays cannot reach the leader either, and
		// an entry layer that marks the member down leaves their sessions
		// open. End them once, on this transition, so they dial the entry
		// again; new ones are refused while the route stays down.
		dropped = f.agents.relay.DropAll()
	}
	if f.log == nil {
		return
	}
	switch {
	case next.down && !wasDown:
		f.log.Warn("route to the database leader is down; this member is not ready and refuses business until it carries again",
			"leader", leader, "this_member", f.memberID(), "failed_probes", next.failures, "agent_sessions_closed", dropped)
	case !next.down && wasDown:
		f.log.Info("route to the database leader carries again; this member is ready", "leader", leader, "this_member", f.memberID())
	}
}

// askReach sends one probe on the forward transport. Only a probe that got
// no answer, or a server error, says the route does not carry: a failed
// dial, TLS handshake or exchange, a timeout, a 5xx. Any other answer came
// back over the route, so it carries:
//   - 204 is the leader's own yes;
//   - a leader whose executable predates the probe answers its unknown path
//     400 or 404, as it answers any request it cannot place (a rolling
//     upgrade that reaches the followers first);
//   - 403 is the leader's verdict on this member's admission, which the
//     material proof acts on, not a fact about the route.
//
// answered is false when the reply says only that the member reached no
// longer leads: the leader observation is behind, which the next
// observation corrects, and says nothing about the route.
func (f *memberForward) askReach(ctx context.Context, proxy *httputil.ReverseProxy, address string) (reached, answered bool) {
	if address == "" {
		return false, true
	}
	attempt, cancel := context.WithTimeout(ctx, cluster.ProcessStorageTier().Stretch(memberReachTimeout))
	defer cancel()
	request, err := http.NewRequestWithContext(attempt, http.MethodGet, "https://"+address+memberReachPath, nil)
	if err != nil {
		return false, true
	}
	response, err := proxy.Transport.RoundTrip(request)
	if err != nil {
		return false, true
	}
	response.Body.Close()
	if response.Header.Get(businessRefusalHeader) == refusalNotTheLeader {
		return false, false
	}
	return response.StatusCode < http.StatusInternalServerError, true
}
