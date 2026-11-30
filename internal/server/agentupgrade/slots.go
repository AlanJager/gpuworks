package agentupgrade

import (
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// DefaultSlots is how many attempts are in flight at once when the server
// says nothing else (Config.Slots). Single-node upgrades and batches share
// the slots.
const DefaultSlots = 8

// What a queued attempt of a live batch waits for (Wait.Code).
const (
	// WaitSlotsFull: every slot is held.
	WaitSlotsFull = "slots_full"
	// WaitConflictsWith: a node that serves a deployment with this one holds
	// a slot (Wait names it); the two are never upgraded together, so a
	// deployment never loses every replica, rank or role to the upgrade.
	WaitConflictsWith = "conflicts_with"
	// WaitOwnAttempt: the node's earlier attempt, of the batch Wait names,
	// still holds its slot.
	WaitOwnAttempt = "own_attempt_held"
	// WaitFirstNode: the batch has no node on the target yet, so it upgrades
	// one at a time (canaryLimit); Wait names the one in flight.
	WaitFirstNode = "first_node_pending"
)

// canaryLimit is how many attempts of one batch hold a slot before any node
// of the batch is known to be on the target: a bad build then reaches one
// node at a time, as when upgrades were serial, and the batch's circuit
// breaker (pauseOnRepeatedUnknownOutcome) pauses it after two unknown
// outcomes. It counts per batch: a single-node upgrade is a batch of one, and
// a success in one batch opens no other, whose nodes may take another
// artifact or follow a changed target.
const canaryLimit = 1

// Wait is why a queued attempt is not dispatched yet. NodeUUID, Name and
// RunID are the attempt it waits for, set for every code but WaitSlotsFull.
type Wait struct {
	Code     string
	RunID    uint
	NodeUUID string
	Name     string
}

// Holder is an attempt that holds a slot.
type Holder struct {
	RunID    uint
	NodeUUID string
	Name     string
	Phase    string
}

// Slots is how many attempts may be in flight at once and the ones that are,
// fleet-wide, oldest first.
type Slots struct {
	Limit   int
	Holders []Holder
}

func (s *Service) slotsView(holders []store.AgentUpgradeItem) Slots {
	out := Slots{Limit: s.cfg.Slots, Holders: make([]Holder, 0, len(holders))}
	for _, h := range holders {
		out.Holders = append(out.Holders, Holder{RunID: h.RunID, NodeUUID: h.NodeUUID, Name: h.Name, Phase: h.Phase})
	}
	return out
}

func (s *Service) holders(items []store.AgentUpgradeItem) []store.AgentUpgradeItem {
	held := s.heldSince()
	out := []store.AgentUpgradeItem{}
	for _, i := range items {
		if i.HoldsSlot(held) {
			out = append(out, i)
		}
	}
	return out
}

// sharing is, for the nodes it was read for, the deployments with an
// instance on each, and the other way round.
type sharing struct {
	asked    map[string]bool
	byNode   map[string]map[uint]bool
	byDeploy map[uint][]string
	readAt   time.Time
}

// shares reports whether nodes a and b serve a deployment together.
func (sh *sharing) shares(a, b string) bool {
	da, db := sh.byNode[a], sh.byNode[b]
	if len(db) < len(da) {
		da, db = db, da
	}
	for d := range da {
		if db[d] {
			return true
		}
	}
	return false
}

// conflicts are the nodes, among those read, that serve a deployment with
// node.
func (sh *sharing) conflicts(node string) []string {
	seen := map[string]bool{node: true}
	var out []string
	for d := range sh.byNode[node] {
		for _, other := range sh.byDeploy[d] {
			if !seen[other] {
				seen[other] = true
				out = append(out, other)
			}
		}
	}
	return out
}

// sharingMaxAge is how long a read of the deployments on the queued and
// in-flight nodes is used: a queue whose nodes wait on each other is read at
// most that often, and a replica placed on a node within it is seen at the
// next read. The age alone bounds it. The bus generations are not trusted to
// say nothing changed: not every write that adds or removes an instance row
// publishes one (a node's deletion removes its leaving instances without an
// instance event), the bus is local to this process, and a write over another
// database connection reaches no bus at all.
const sharingMaxAge = 5 * time.Second

// sharingCache keeps the last read; the runner and the views share it.
type sharingCache struct {
	mu   sync.Mutex
	last *sharing
}

// sharingOf is the deployments the nodes serve, read once for all of them
// (store.DeploymentsOnNodes) unless the last read covers them and is younger
// than sharingMaxAge.
func (s *Service) sharingOf(nodes []string) (*sharing, error) {
	now := s.now()
	c := &s.sharing
	c.mu.Lock()
	defer c.mu.Unlock()
	if last := c.last; last != nil {
		age := now.Sub(last.readAt)
		fresh := age >= 0 && age < sharingMaxAge
		covered := true
		for _, n := range nodes {
			if !last.asked[n] {
				covered = false
				break
			}
		}
		if fresh && covered {
			return last, nil
		}
	}
	rows, err := s.st.DeploymentsOnNodes(nodes)
	if err != nil {
		return nil, err
	}
	sh := &sharing{asked: make(map[string]bool, len(nodes)), byNode: map[string]map[uint]bool{}, byDeploy: map[uint][]string{}, readAt: now}
	for _, n := range nodes {
		sh.asked[n] = true
	}
	for _, r := range rows {
		if sh.byNode[r.NodeUUID] == nil {
			sh.byNode[r.NodeUUID] = map[uint]bool{}
		}
		sh.byNode[r.NodeUUID][r.DeploymentID] = true
		sh.byDeploy[r.DeploymentID] = append(sh.byDeploy[r.DeploymentID], r.NodeUUID)
	}
	c.last = sh
	return sh, nil
}

// scheduler hands out the slots in one pass: the queue in its order, each
// attempt taking a free slot unless its own node or a node it shares a
// deployment with holds one, or its batch is still on its first node, in
// which case the next attempt is looked at.
type scheduler struct {
	limit int
	// held is the attempts holding a slot, or taken in this pass, oldest first.
	held  []store.AgentUpgradeItem
	share *sharing
	// opened is the batches with a node known to be on the target.
	opened map[uint]bool
}

func newScheduler(limit int, holders []store.AgentUpgradeItem, share *sharing, opened map[uint]bool) *scheduler {
	return &scheduler{limit: limit, held: append([]store.AgentUpgradeItem(nil), holders...), share: share, opened: opened}
}

// runLimit is how many of the batch's attempts may hold a slot, 0 for no
// limit of its own.
func (sc *scheduler) runLimit(runID uint) int {
	if sc.opened[runID] {
		return 0
	}
	return canaryLimit
}

func (sc *scheduler) full() bool { return len(sc.held) >= sc.limit }

// wait is why the attempt cannot take a slot now, nil when it can.
func (sc *scheduler) wait(i store.AgentUpgradeItem) *Wait {
	for _, h := range sc.held {
		if h.NodeUUID == i.NodeUUID {
			return &Wait{Code: WaitOwnAttempt, RunID: h.RunID, NodeUUID: h.NodeUUID, Name: h.Name}
		}
	}
	for _, h := range sc.held {
		if sc.share.shares(i.NodeUUID, h.NodeUUID) {
			return &Wait{Code: WaitConflictsWith, RunID: h.RunID, NodeUUID: h.NodeUUID, Name: h.Name}
		}
	}
	if limit := sc.runLimit(i.RunID); limit > 0 {
		var first *store.AgentUpgradeItem
		inRun := 0
		for index, h := range sc.held {
			if h.RunID == i.RunID {
				if first == nil {
					first = &sc.held[index]
				}
				inRun++
			}
		}
		if inRun >= limit {
			return &Wait{Code: WaitFirstNode, RunID: first.RunID, NodeUUID: first.NodeUUID, Name: first.Name}
		}
	}
	if sc.full() {
		return &Wait{Code: WaitSlotsFull}
	}
	return nil
}

func (sc *scheduler) take(i store.AgentUpgradeItem) { sc.held = append(sc.held, i) }

// untake gives back the slot of an attempt that did not start after all.
func (sc *scheduler) untake(i store.AgentUpgradeItem) {
	for index, h := range sc.held {
		if h.ID == i.ID {
			sc.held = append(sc.held[:index], sc.held[index+1:]...)
			return
		}
	}
}

// claim is the store's rule for the attempt's claim: the same limit, and the
// nodes it must not be in flight beside.
func (s *Service) claim(sc *scheduler, i store.AgentUpgradeItem) store.AgentUpgradeSlots {
	return store.AgentUpgradeSlots{Limit: sc.limit, RunLimit: sc.runLimit(i.RunID), HeldSince: s.heldSince(), Conflicts: sc.share.conflicts(i.NodeUUID)}
}

// dispatchable is the queued attempts of batches that dispatch (not paused,
// interrupted or stopped), in the queue's order.
func dispatchable(items []store.AgentUpgradeItem, runs []store.AgentUpgradeRun) []store.AgentUpgradeItem {
	live := map[uint]bool{}
	for _, r := range runs {
		live[r.ID] = r.PauseReason == "" && r.InterruptedReason == "" && r.StopRequestedAt == nil
	}
	var out []store.AgentUpgradeItem
	for _, i := range items {
		if i.Phase == "queued" && live[i.RunID] {
			out = append(out, i)
		}
	}
	return out
}

// schedule is the pass's scheduler over the pending attempts, and the live
// queue it hands slots to.
func (s *Service) schedule(items []store.AgentUpgradeItem, runs []store.AgentUpgradeRun) (*scheduler, []store.AgentUpgradeItem, error) {
	holders := s.holders(items)
	queue := dispatchable(items, runs)
	if len(queue) == 0 {
		return newScheduler(s.cfg.Slots, holders, &sharing{}, nil), nil, nil
	}
	nodes := make([]string, 0, len(queue)+len(holders))
	for _, i := range holders {
		nodes = append(nodes, i.NodeUUID)
	}
	for _, i := range queue {
		nodes = append(nodes, i.NodeUUID)
	}
	share, err := s.sharingOf(nodes)
	if err != nil {
		return nil, nil, err
	}
	var runIDs []uint
	for _, i := range queue {
		if len(runIDs) == 0 || runIDs[len(runIDs)-1] != i.RunID {
			runIDs = append(runIDs, i.RunID)
		}
	}
	opened, err := s.st.AgentUpgradeRunsWithSuccess(runIDs)
	if err != nil {
		return nil, nil, err
	}
	return newScheduler(s.cfg.Slots, holders, share, opened), queue, nil
}

// waits is why each queued attempt of a live batch waits, by item id; an
// attempt the next pass dispatches has none. It is an approximation of that
// pass: the pass skips a node that went offline or changed (start) and gives
// its slot to the next one, which this does not foresee, so a node shown as
// waiting for a slot may start ahead of one shown as starting.
func (s *Service) waits(items []store.AgentUpgradeItem, runs []store.AgentUpgradeRun) (map[uint]*Wait, error) {
	sc, queue, err := s.schedule(items, runs)
	if err != nil {
		return nil, err
	}
	out := make(map[uint]*Wait, len(queue))
	for _, i := range queue {
		if w := sc.wait(i); w != nil {
			out[i.ID] = w
			continue
		}
		sc.take(i)
	}
	return out, nil
}
