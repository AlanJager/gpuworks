package testenv

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/network"
)

// TestOwnEnginePortsAreDisjointPerNode holds WithOwnEnginePorts: each node
// that asks reports a range of its own, as an agent started with
// --engine-ports does, no two of them overlap, and a node that does not ask
// reports none and keeps the server's.
//
//	go test ./internal/testenv -count=1 -run '^TestOwnEnginePortsAreDisjointPerNode$'
func TestOwnEnginePortsAreDisjointPerNode(t *testing.T) {
	e := New(t)
	a := e.AddNode("own-a", WithOwnEnginePorts())
	b := e.AddNode("own-b", WithOwnEnginePorts())
	plain := e.AddNode("plain")
	reported := func(n *Node) (*proto.PortRange, bool) {
		node, err := e.Store().NodeByUUID(n.UUID)
		if err != nil || node == nil {
			return nil, false
		}
		inv := network.Inventory(*node)
		if inv == nil {
			return nil, false
		}
		return inv.EnginePortRange, true
	}
	var ra, rb *proto.PortRange
	if !e.EventuallyNoFail(30*time.Second, func() bool {
		var okA, okB, okPlain bool
		ra, okA = reported(a)
		rb, okB = reported(b)
		_, okPlain = reported(plain)
		return okA && okB && okPlain && ra != nil && rb != nil
	}) {
		t.Fatalf("the nodes did not report their own ranges: a %v, b %v", ra, rb)
	}
	if *ra != *a.enginePorts || *rb != *b.enginePorts {
		t.Fatalf("reported a %v b %v, reserved a %v b %v", ra, rb, a.enginePorts, b.enginePorts)
	}
	if !ra.Valid() || !rb.Valid() || ra.Start <= rb.End && rb.Start <= ra.End {
		t.Fatalf("the nodes' own ranges overlap or are not valid: a %v, b %v", ra, rb)
	}
	if r, _ := reported(plain); r != nil || plain.enginePorts != nil {
		t.Fatalf("a node that did not ask reports a range of its own: %v", r)
	}
}
