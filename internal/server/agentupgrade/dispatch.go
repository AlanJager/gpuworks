package agentupgrade

import (
	"context"
	"errors"
	"slices"
	"sync"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// dispatch hands the free slots to the live queue, in its order: an attempt
// whose node, or a node it serves a deployment with, holds a slot is passed
// over for the next one, so a conflict does not idle the slots. Each attempt
// it starts is claimed here, in the store, under the same rule
// (store.AgentUpgradeSlots), and carried on by its own goroutine, so a slow
// drain or transfer holds only its own slot. With every slot held it reads
// nothing more.
func (s *Service) dispatch(ctx context.Context, items []store.AgentUpgradeItem) error {
	if len(s.holders(items)) >= s.cfg.Slots {
		return nil
	}
	queued := false
	for _, i := range items {
		queued = queued || i.Phase == "queued"
	}
	if !queued {
		return nil
	}
	runs, err := s.st.AgentUpgradeRuns()
	if err != nil {
		return err
	}
	byID := make(map[uint]store.AgentUpgradeRun, len(runs))
	for _, r := range runs {
		byID[r.ID] = r
	}
	sc, queue, err := s.schedule(items, runs)
	if err != nil {
		return err
	}
	for _, i := range queue {
		if sc.full() {
			return nil
		}
		if sc.wait(i) != nil {
			continue
		}
		slots := s.claim(sc, i)
		sc.take(i)
		started, err := s.start(ctx, byID[i.RunID], i, slots)
		if err != nil {
			return err
		}
		if !started {
			sc.untake(i)
		}
	}
	return nil
}

// start judges a queued attempt on its node as it is now and claims it,
// reporting whether it took a slot. A node that can no longer be upgraded is
// skipped, with why. What its drain waits for is read before the claim, so a
// failed read leaves the attempt queued.
func (s *Service) start(ctx context.Context, run store.AgentUpgradeRun, item store.AgentUpgradeItem, slots store.AgentUpgradeSlots) (bool, error) {
	conn, online := s.cfg.Transport.AgentUpgradeConnection(item.NodeUUID)
	now := s.now()
	skip := func(reason, detail string) (bool, error) {
		_, err := s.st.UpdateAgentUpgradeItem(item.ID, []string{"queued"}, map[string]any{"phase": "skipped", "reason": reason, "error": detail, "finished_at": now})
		s.notify()
		return false, err
	}
	if !online || conn.SessionID == "" {
		return skip("offline", "node went offline before dispatch")
	}
	if conn.Version == run.TargetVersion {
		return skip("already_current", "the agent already matches the target")
	}
	if item.Transport == "push" && !slices.Contains(conn.Caps, proto.CapUpgradePush) {
		return skip("capabilities_changed", "agent capabilities changed; preview again")
	}
	node, err := s.st.NodeByUUID(item.NodeUUID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return skip("node_deleted", "node was deleted before dispatch")
		}
		return false, err
	}
	if proto.AgentBinaryName(node.OS, node.Arch) != item.ArtifactName {
		return skip("platform_changed", "the agent platform changed; preview again")
	}
	if node.KubeClusterID != 0 && !slices.Contains(conn.Caps, proto.CapKubeBinaryUpgrade) {
		return skip("kubernetes", "the agent could not start from the node's state directory and runs its image's own binary, which an upgrade cannot replace")
	}
	if item.Transport == "pull" && node.ConnectMode == "server_dial" {
		return skip("legacy_unverified", "this older server-dial agent cannot prove a download address")
	}
	// The upgrade restarts the agent under whatever serves on the node: when
	// its deployments are served elsewhere, let those requests finish first,
	// routed there meanwhile (drain.go).
	set, err := s.planDrain(node)
	if err != nil {
		return false, err
	}
	if s.holds.requeues(item.ID) >= maxDrainRequeues {
		// The node reconnected under every drain so far: waiting again would
		// hold its slot without ever upgrading it, so this dispatch does not
		// wait.
		set = nil
	}
	if len(set) > 0 {
		claimed, err := s.st.ClaimAgentUpgradeDrain(item.ID, now, slots)
		if err != nil || !claimed {
			return false, err
		}
		item.Phase, item.StartedAt = "draining", &now
		// Taken before the pass ends, so the next pass sees the drain held
		// here and does not return the attempt to the queue.
		s.holds.take(item.ID, s.cfg.Gateway, set)
		s.notify()
	} else {
		deadline := now.Add(s.cfg.TransferTimeout + s.cfg.ConfirmTimeout)
		claimed, err := s.st.ClaimAgentUpgrade(item.ID, conn.SessionID, now, deadline, slots)
		if err != nil || !claimed {
			return false, err
		}
		item.BaselineSessionID, item.StartedAt, item.DeadlineAt, item.Phase = conn.SessionID, &now, &deadline, "transferring"
	}
	s.dispatches.goCarry(func() error { return s.carry(ctx, run, item, conn, set) })
	return true, nil
}

// carry takes a claimed attempt through its drain, when it has one, and its
// transfer. It runs on its own goroutine; what it changes it changes by
// compare-and-set, so a pass that settles the attempt meanwhile wins.
func (s *Service) carry(ctx context.Context, run store.AgentUpgradeRun, item store.AgentUpgradeItem, conn Connection, set drainSet) error {
	if len(set) > 0 {
		ok, err := s.drain(ctx, &item, set)
		if err != nil || !ok {
			return err
		}
		// A node that reconnected, or went, while it drained is judged again
		// from the queue, with the checks of start, on its new session.
		baseline := conn.SessionID
		var online bool
		if conn, online = s.cfg.Transport.AgentUpgradeConnection(item.NodeUUID); !online || conn.SessionID != baseline {
			return s.requeueDrain(item)
		}
		now := s.now()
		if ok, err := s.dispatchDrained(&item, conn.SessionID, now, now.Add(s.cfg.TransferTimeout+s.cfg.ConfirmTimeout)); err != nil || !ok {
			return err
		}
	}
	return s.transfer(ctx, run, item, conn)
}

// transfer sends the dispatched attempt its fixed artifact, or asks its agent
// to fetch it, and records what is known of the outcome.
func (s *Service) transfer(ctx context.Context, run store.AgentUpgradeRun, item store.AgentUpgradeItem, conn Connection) error {
	m, err := s.loadManifest(run.ID)
	if err != nil {
		return s.artifactFailure(item, err)
	}
	a, ok := m[item.ArtifactName]
	if !ok {
		return s.artifactFailure(item, errors.New("the fixed artifact is missing from the manifest"))
	}
	binary, err := s.readArtifact(a)
	if err != nil {
		return s.artifactFailure(item, err)
	}
	transferCtx, cancel := context.WithTimeout(ctx, s.cfg.TransferTimeout)
	defer cancel()
	if item.Transport == "push" {
		err = s.cfg.Transport.PushAgentUpgrade(transferCtx, item.NodeUUID, conn.SessionID, a.Name, binary)
	} else {
		err = s.cfg.Transport.RequestAgentUpgrade(transferCtx, item.NodeUUID, conn.SessionID)
	}
	if ctx.Err() != nil {
		s.holds.release(item.ID)
		_, saveErr := s.st.UpdateAgentUpgradeItem(item.ID, []string{"transferring"}, map[string]any{"phase": "observing_recovery", "reason": "server_stopped", "error": "server stopped while the upgrade outcome was pending"})
		return saveErr
	}
	if err != nil {
		var rejected *RejectedError
		if errors.As(err, &rejected) && !rejected.Busy {
			return s.finish(item, "failed", "agent_rejected", err.Error())
		}
		// The transfer failed: the agent most likely did not restart, and the
		// node's instances serve on, so they are preferred again at once
		// rather than for as long as the outcome stays open.
		s.holds.release(item.ID)
		_, saveErr := s.st.UpdateAgentUpgradeItem(item.ID, []string{"transferring"}, map[string]any{"phase": "observing_recovery", "reason": "transport_uncertain", "error": err.Error()})
		s.notify()
		return saveErr
	}
	if item.Transport == "push" {
		confirmDeadline := s.now().Add(s.cfg.ConfirmTimeout)
		_, err = s.st.UpdateAgentUpgradeItem(item.ID, []string{"transferring"}, map[string]any{"phase": "waiting_registration", "deadline_at": confirmDeadline})
	}
	s.notify()
	return err
}

// dispatches are the goroutines carrying claimed attempts. Run waits for them
// before it returns; a failure is logged, and the last one is kept for wait.
type dispatches struct {
	wg     sync.WaitGroup
	mu     sync.Mutex
	failed error
	log    func(error)
}

func (d *dispatches) goCarry(carry func() error) {
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		if err := carry(); err != nil {
			d.mu.Lock()
			d.failed = err
			d.mu.Unlock()
			if d.log != nil {
				d.log(err)
			}
		}
	}()
}

// wait waits for every carry under way and returns the last failure since
// the previous wait.
func (d *dispatches) wait() error {
	d.wg.Wait()
	d.mu.Lock()
	defer d.mu.Unlock()
	err := d.failed
	d.failed = nil
	return err
}
