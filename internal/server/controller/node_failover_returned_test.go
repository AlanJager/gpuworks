package controller

import (
	"fmt"
	"sort"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The ranks the server counts as returned work are those of the undone
// moves the controller keeps, of every deployment, each on the node it was
// moved off and goes back to; a move not undone yet, and a forgotten one,
// are not.
func TestReturnedRanksAreTheUndoneMoves(t *testing.T) {
	c := New(nil, &distributedTestHub{online: map[string]bool{}}, nil)
	unit := planning.PDUnit{NodeUUID: "home", Followers: []planning.PDRank{{NodeUUID: "b"}}}
	c.failover.set(7, []failoverMove{
		{Unit: 0, Rank: 1, From: "b", To: "spare", unitAfter: unit, returned: true},
		{Unit: 1, Rank: 0, From: "c", To: "spare", unitAfter: unit},
	})
	c.failover.set(8, []failoverMove{{Unit: 0, Rank: 0, From: "home", To: "spare", unitAfter: unit, returned: true}})
	got := c.Retries().ReturnedRanks()
	sort.Slice(got, func(i, j int) bool { return got[i].DeploymentID < got[j].DeploymentID })
	if fmt.Sprint(got) != fmt.Sprint([]store.ReturnedRank{{DeploymentID: 7, NodeUUID: "b"}, {DeploymentID: 8, NodeUUID: "home"}}) {
		t.Fatalf("returned ranks = %+v", got)
	}
	c.failover.forgetMoves(8)
	c.failover.forgetStopped(7)
	if got := c.Retries().ReturnedRanks(); len(got) != 0 {
		t.Fatalf("returned ranks after the moves were forgotten = %+v", got)
	}
}
