//go:build linux && dqlite

package app

import (
	"sync/atomic"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/requestdrain"
)

// A business generation shares what lives for the member process with its
// closed member. Its forwarder answers rule 3 of ADR 0109 decision 13 by
// the upgrade hold, so a generation without the closed member's hold would
// answer no_known_leader and leader_unreachable with their own codes while
// the member reopens.
func TestBusinessGenerationSharesTheClosedMembersState(t *testing.T) {
	closed := &memberRuntime{refusals: newBusinessRefusals(), upgradeHold: newClusterUpgradeHold(nil),
		certificates: new(atomic.Pointer[memberCertificateRenewer]), route: &memberRoute{}}
	grace := &proofGrace{}
	gate := newBusinessHandlerGate()
	requests := newGenerationRequests(closed.refusals)
	generation := closed.generationRuntime(nil, nil, true, grace, gate, func() *requestdrain.Set { return requests })
	switch {
	case generation.upgradeHold != closed.upgradeHold:
		t.Fatal("the generation has its own upgrade hold")
	case generation.refusals != closed.refusals:
		t.Fatal("the generation has its own refusal counts")
	case generation.certificates != closed.certificates:
		t.Fatal("the generation has its own certificate renewer")
	case generation.route != closed.route:
		t.Fatal("the generation has its own member route")
	case generation.admitted == nil || generation.admitted() != requests:
		t.Fatal("the generation's member route does not count requests in the owner's request set")
	case generation.gate != gate:
		t.Fatal("the generation does not borrow the closed member's gate")
	case generation.grace != grace || !generation.borrowed || !generation.holdScheduling:
		t.Fatalf("grace=%t borrowed=%t holdScheduling=%t", generation.grace == grace, generation.borrowed, generation.holdScheduling)
	}
}
