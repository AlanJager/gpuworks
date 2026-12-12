package app

import (
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Overlaps are the cards charged more than they hold with replicas of two or
// more sleepable deployments that share cards by yield policy awake on them
// (planning.Overcommitted), one holder per deployment. With on nil it reads
// the sharing deployments (cached by the store) and their instances, of
// which only the rows written since the last such look are read again
// (sharingInstances); otherwise only the deployments then on those cards,
// and only those cards. A node's ledger is read only for a node with such a
// card. Sharing deployments are single-node, so an instance is a whole
// replica.
func (a *residencyAdapter) Overlaps(on []automation.Overlap) ([]automation.Overlap, error) {
	sharing, err := a.store.SharingDeployments()
	if err != nil || len(sharing) < 2 {
		return nil, err
	}
	var only map[planning.Card]bool
	var holders map[uint]bool
	if on != nil {
		only, holders = map[planning.Card]bool{}, map[uint]bool{}
		for _, o := range on {
			only[planning.Card{NodeID: o.NodeID, Index: o.GPU}] = true
			for _, h := range o.Holders {
				holders[h.DeploymentID] = true
			}
		}
	}
	deps := make(map[uint]*store.Deployment, len(sharing))
	ids := make([]uint, 0, len(sharing))
	for i := range sharing {
		if sharing[i].Sleepable && (holders == nil || holders[sharing[i].ID]) {
			deps[sharing[i].ID] = &sharing[i]
			ids = append(ids, sharing[i].ID)
		}
	}
	if len(ids) < 2 {
		return nil, nil
	}
	var overlaps []planning.CardOverlap
	if on == nil {
		overlaps, err = a.everyOverlap(deps, ids)
	} else {
		var insts []store.Instance
		if insts, err = a.store.InstancesForDeployments(ids); err == nil {
			overlaps, err = planning.Overcommitted(a.store, a.orders.Sightings(), deps, insts, a.ledger, only, a.now())
		}
	}
	if err != nil {
		return nil, err
	}
	out := make([]automation.Overlap, 0, len(overlaps))
	for _, o := range overlaps {
		overlap := automation.Overlap{NodeID: o.Card.NodeID, GPU: o.Card.Index}
		for _, m := range o.Members {
			overlap.Holders = append(overlap.Holders, automation.Holder{
				DeploymentID: m.Deployment.ID, Name: m.Deployment.Name, Policy: m.Deployment.Policy(),
				Instances: m.Instances, Starting: m.Starting, Waking: m.Waking,
			})
		}
		out = append(out, overlap)
	}
	return out, nil
}

// sharingInstancesMaxAge is how long a tick's look keeps an instance row
// whose version has not moved before reading it again all the same
// (store.KeptInstances): a write that set no updated_at is seen this late at
// most. No write the store makes to an instance is one.
const sharingInstancesMaxAge = 5 * time.Minute

// sharingLook is what a tick's look at every card keeps for the next one:
// the sharing deployments' instances (kept reads again only the rows written
// since) and the cards two or more of them are awake on (together), which
// depends on those rows alone and is worked out again only when one of them
// changed, and then decoding only the rows read again (awake). A tick comes every ten seconds and, at the platform's scale
// target, asks about thousands of instances of which a few changed; without
// this every tick read and decoded them all. It belongs to one adapter, so
// to one term, and is used from the evaluator's loop; mu is its own.
type sharingLook struct {
	mu   sync.Mutex
	kept *store.KeptInstances
	// awake remembers which instance is charged awake, decoded from its
	// desired state once per row read.
	awake    planning.AwakeMemo
	together map[planning.Card][]store.Instance
	looked   bool
}

// everyOverlap is planning.Overcommitted over every instance of the sharing
// deployments ids (deps, by id). A card's ledger and a wake in flight are
// read every time, as they change without an instance row of these
// deployments changing.
func (a *residencyAdapter) everyOverlap(deps map[uint]*store.Deployment, ids []uint) ([]planning.CardOverlap, error) {
	l := &a.look
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.kept == nil {
		l.kept = store.NewKeptInstances(sharingInstancesMaxAge)
	}
	insts, readAgain, changed, err := a.store.SharingInstancesKept(l.kept, ids)
	if err != nil {
		return nil, err
	}
	if changed || !l.looked {
		l.together, l.looked = l.awake.Together(insts, readAgain), true
	}
	if len(l.together) == 0 {
		return nil, nil
	}
	return planning.OvercommittedAmong(a.store, a.orders.Sightings(), deps, insts, l.together, a.ledger, nil, a.now())
}

// ledger is a node's GPU ledger (planning.GPUAllocations).
func (a *residencyAdapter) ledger(nodeID uint) (map[int]planning.GPUAllocation, error) {
	node, err := a.store.NodeByID(nodeID)
	if err != nil {
		return nil, err
	}
	return planning.GPUAllocations(a.store, node), nil
}
