package app

import (
	"sort"

	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Overlaps are the cards charged more than they hold with replicas of two or
// more sleepable deployments that share cards by yield policy awake on them
// (planning.AwakeTogether), one holder per deployment. It reads the sharing
// deployments (cached by the store) and their instances once, and a node's
// ledger only for a node with such a card: on a fleet where none overlaps it
// reads no ledger. Sharing deployments are single-node, so an instance is a
// whole replica.
func (a *residencyAdapter) Overlaps() ([]automation.Overlap, error) {
	sharing, err := a.store.SharingDeployments()
	if err != nil || len(sharing) < 2 {
		return nil, err
	}
	deps := make(map[uint]*store.Deployment, len(sharing))
	ids := make([]uint, 0, len(sharing))
	for i := range sharing {
		if sharing[i].Sleepable {
			deps[sharing[i].ID] = &sharing[i]
			ids = append(ids, sharing[i].ID)
		}
	}
	insts, err := a.store.InstancesForDeployments(ids)
	if err != nil {
		return nil, err
	}
	together := planning.AwakeTogether(insts)
	if len(together) == 0 {
		return nil, nil
	}
	byDeployment := map[uint][]store.Instance{}
	for _, in := range insts {
		byDeployment[in.DeploymentID] = append(byDeployment[in.DeploymentID], in)
	}
	cards := make([]planning.Card, 0, len(together))
	for card := range together {
		cards = append(cards, card)
	}
	sort.Slice(cards, func(i, j int) bool {
		if cards[i].NodeID != cards[j].NodeID {
			return cards[i].NodeID < cards[j].NodeID
		}
		return cards[i].Index < cards[j].Index
	})
	ledgers := map[uint]map[int]planning.GPUAllocation{}
	var out []automation.Overlap
	for _, card := range cards {
		ledger, ok := ledgers[card.NodeID]
		if !ok {
			node, err := a.store.NodeByID(card.NodeID)
			if err != nil {
				return nil, err
			}
			ledger = planning.GPUAllocations(a.store, node)
			ledgers[card.NodeID] = ledger
		}
		if !ledger[card.Index].Overcommitted {
			continue
		}
		overlap := automation.Overlap{NodeID: card.NodeID, GPU: card.Index}
		at := map[uint]int{}
		for i := range together[card] {
			in := &together[card][i]
			dep := deps[in.DeploymentID]
			index, ok := at[dep.ID]
			if !ok {
				at[dep.ID] = len(overlap.Holders)
				overlap.Holders = append(overlap.Holders, automation.Holder{DeploymentID: dep.ID, Name: dep.Name, Policy: dep.Policy()})
				index = len(overlap.Holders) - 1
			}
			h := &overlap.Holders[index]
			h.Instances = append(h.Instances, in.UUID)
			h.Starting = h.Starting || planning.InstanceStarting(in)
			h.Waking = h.Waking || planning.WakeInFlight(byDeployment[dep.ID], in)
		}
		sort.Slice(overlap.Holders, func(i, j int) bool { return overlap.Holders[i].DeploymentID < overlap.Holders[j].DeploymentID })
		out = append(out, overlap)
	}
	return out, nil
}
