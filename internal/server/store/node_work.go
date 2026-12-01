package store

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// NodeWork is a node's hold facts and how many of its instances are
// active: those that hold a claim on its cards (proto.InstanceClaimsCards),
// starting, running, asleep or still on their way out. It is not part of
// NodeHoldFacts, which every status report builds from the node row inside
// the writer's transaction: counting the instances there would cost a query
// on every report.
type NodeWork struct {
	NodeHoldFacts
	// ActiveInstances counts the node's instances in every state but
	// stopped and failed, and its failed instances whose sleep or wake order
	// failed (phase sleep), whose engine may still own the cards. A held
	// node keeps them: holds never evict.
	ActiveInstances int
}

// activeInstanceWhere is the SQL test of an active instance over the
// instances table, with its arguments: proto.InstanceClaimsCards written in
// the same shape, state <> stopped AND (state <> failed OR phase = sleep),
// so a state the Go rule does not name (an empty one, one added later) is
// active in both or in neither (TestActiveInstanceWhereIsTheClaimRule).
func activeInstanceWhere() (string, []any) {
	return "instances.state <> ? AND (instances.state <> ? OR instances.phase = ?)", []any{proto.InstStopped, proto.InstFailed, proto.PhaseSleep}
}

// nodeFleetWorkQuery reads every node's hold facts and active instances in
// one statement: the nodes in id order (the primary key, so no sort), each
// with a count of its instances looked up by idx_instances_node_id
// (TestNodeWorkQueryPlans).
func nodeFleetWorkQuery() (string, []any) {
	where, args := activeInstanceWhere()
	return `SELECT nodes.id, nodes.uuid, nodes.created_at, nodes.gpu_count, nodes.gpu_vendor, nodes.kube_cluster_id,
	(SELECT COUNT(*) FROM instances WHERE instances.node_id = nodes.id AND ` + where + `) AS active_instances
	FROM nodes ORDER BY nodes.id`, args
}

type nodeWorkRow struct {
	Node
	ActiveInstances int
}

// NodeFleetWork is NodeFleet with each node's active instances
// (NodeWork.ActiveInstances), ordered by id, in one query on the read pool.
// It is for a holder that ranks the nodes it holds by whether they run
// work: at boot, and for a recompute after NodeFleetTopic events,
// coalesced; never per status report or per event, and never from inside a
// hook (SchedulingHolder.Hold, a NodeEnrollmentGuard).
func (s *Store) NodeFleetWork(ctx context.Context) ([]NodeWork, error) {
	query, args := nodeFleetWorkQuery()
	var rows []nodeWorkRow
	if err := s.reader().WithContext(ctx).Raw(query, args...).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]NodeWork, len(rows))
	for i := range rows {
		out[i] = NodeWork{NodeHoldFacts: nodeHoldFacts(&rows[i].Node), ActiveInstances: rows[i].ActiveInstances}
	}
	return out, nil
}

// busyNodesQuery reads the nodes that have an active instance: the nodes
// in id order, each with an index lookup of its instances that stops at the
// first active one (TestNodeWorkQueryPlans). A deleted node is not in it.
func busyNodesQuery() (string, []any) {
	where, args := activeInstanceWhere()
	return `SELECT nodes.id FROM nodes WHERE EXISTS (SELECT 1 FROM instances WHERE instances.node_id = nodes.id AND ` + where + `)`, args
}

// busyNodes is the set of nodes that have an active instance.
func (s *Store) busyNodes(ctx context.Context) (map[uint]bool, error) {
	query, args := busyNodesQuery()
	var ids []uint
	if err := s.reader().WithContext(ctx).Raw(query, args...).Scan(&ids).Error; err != nil {
		return nil, err
	}
	out := make(map[uint]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

const (
	// NodeWorkFloor is how often the watch may read which nodes are busy
	// while instances keep changing: a fleet whose instances change every
	// second costs one read every two seconds, not one per change.
	NodeWorkFloor = 2 * time.Second
	// NodeWorkMaxAge is how long the watch goes without reading when no
	// instance change is announced (a write of another process): such a
	// change is announced this late at most.
	NodeWorkMaxAge = time.Minute
)

// NodeWorkWatch announces, on NodeFleetTopic as NodeWorkChanged, every node
// whose active instances went from none to some or from some to none. It
// reads nothing until it is armed (Arm, which Host.NodeFleetWork calls
// before its first read), so a server whose modules never ask for the work
// of the fleet spends nothing on it. Once armed, Run reads the set of busy
// nodes after instance changes (the bus's "instance" generation, which
// progress counters never move), at most once per floor, and at least once
// per maxAge; it compares the set with the last one it read, so a node
// that gains a second instance, or loses one of two, is not announced, and
// neither is one that goes from none to some and back to none between two
// reads: a holder acts on which nodes run work now, which that node never
// changed.
type NodeWorkWatch struct {
	st            *Store
	log           *slog.Logger
	floor, maxAge time.Duration
	// read is the busy set's read (Store.busyNodes; a test injects a
	// failing one).
	read func(context.Context) (map[uint]bool, error)

	// mu guards what the last read saw: the busy set, the instance
	// generation it was read at and when.
	mu     sync.Mutex
	armed  bool
	busy   map[uint]bool
	gen    uint64
	readAt time.Time
}

// NewNodeWorkWatch is the watch of st's nodes' work, reading at most once
// per floor and at least once per maxAge once armed.
func NewNodeWorkWatch(st *Store, log *slog.Logger, floor, maxAge time.Duration) *NodeWorkWatch {
	if log == nil {
		log = slog.Default()
	}
	return &NodeWorkWatch{st: st, log: log, floor: floor, maxAge: maxAge, read: st.busyNodes}
}

// Arm reads the busy set the first announcements are measured against,
// once; later calls return at once. A failed read leaves the watch
// unarmed, so the next call tries again. A caller that reads the fleet
// after Arm returns misses no change: any change after the baseline was
// read is announced.
func (w *NodeWorkWatch) Arm(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.armed {
		return nil
	}
	gen := w.generation()
	busy, err := w.read(ctx)
	if err != nil {
		return err
	}
	w.armed, w.busy, w.gen, w.readAt = true, busy, gen, elapsedClock()
	return nil
}

func (w *NodeWorkWatch) generation() uint64 {
	if w.st.Bus == nil {
		return 0
	}
	return w.st.Bus.Generation("instance")
}

// Run checks once per floor whether an instance changed since the last
// read (or maxAge passed) and, if so, reads the busy set again and
// announces the nodes that changed. A failed read is logged and tried again
// after a backoff that starts at the floor and doubles up to maxAge. It
// returns when ctx ends and may be run again afterwards.
func (w *NodeWorkWatch) Run(ctx context.Context) {
	tick := time.NewTicker(w.floor)
	defer tick.Stop()
	backoff, retryAt := w.floor, time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			if now.Before(retryAt) {
				continue
			}
			if err := w.refresh(ctx, now); err != nil {
				if ctx.Err() != nil {
					return
				}
				w.log.Warn("read which nodes run instances", "err", err, "retry_in", backoff)
				retryAt = now.Add(backoff)
				backoff = min(2*backoff, w.maxAge)
				continue
			}
			backoff, retryAt = w.floor, time.Time{}
		}
	}
}

// refresh reads the busy set again when an instance changed since the last
// read or maxAge passed, and announces every node whose busyness changed.
func (w *NodeWorkWatch) refresh(ctx context.Context, now time.Time) error {
	w.mu.Lock()
	gen := w.generation()
	if !w.armed || (gen == w.gen && now.Sub(w.readAt) < w.maxAge) {
		w.mu.Unlock()
		return nil
	}
	busy, err := w.read(ctx)
	if err != nil {
		w.mu.Unlock()
		return err
	}
	var changed []uint
	for id := range busy {
		if !w.busy[id] {
			changed = append(changed, id)
		}
	}
	for id := range w.busy {
		if !busy[id] {
			changed = append(changed, id)
		}
	}
	w.busy, w.gen, w.readAt = busy, gen, now
	w.mu.Unlock()
	for _, id := range changed {
		w.st.publishNodeFleet(id, NodeWorkChanged)
	}
	return nil
}
