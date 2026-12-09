package planning

import (
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ChargedAwake says the ledger charges the instance's claim in full and no
// sleep is ordered for it: running or still starting with no sleep intent,
// awake or with its wake in flight (WakeInFlight). One whose sleep is
// ordered is on its way down and is not counted, landed or not; one that
// failed holds its claim but serves nothing a sleep would end.
func ChargedAwake(in *store.Instance) bool {
	return (in.State == proto.InstRunning || InstanceStarting(in)) && InstanceSleepIntent(in) == 0
}

// AwakeTogether are the cards on which instances of two or more deployments
// are ChargedAwake, with those instances, from rows the caller read (the
// instances of the deployments that share cards by yield policy). Whether
// such a card is charged more than it holds is its node's ledger's to say
// (GPUAllocation.Overcommitted): deployments that fit together may all be
// awake. So only these cards' nodes need the ledger read.
func AwakeTogether(insts []store.Instance) map[Card][]store.Instance {
	onCard := map[Card][]store.Instance{}
	for _, in := range insts {
		if !ChargedAwake(&in) {
			continue
		}
		for _, gpu := range parseInts(in.GPUIndexes) {
			card := Card{NodeID: in.NodeID, Index: gpu}
			onCard[card] = append(onCard[card], in)
		}
	}
	for card, there := range onCard {
		first := there[0].DeploymentID
		shared := false
		for _, in := range there[1:] {
			if in.DeploymentID != first {
				shared = true
				break
			}
		}
		if !shared {
			delete(onCard, card)
		}
	}
	return onCard
}
