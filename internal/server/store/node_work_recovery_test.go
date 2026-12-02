package store

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// recoveryDeployment creates a deployment in state over nodes.
func recoveryDeployment(t *testing.T, s *Store, name string, state DeploymentState, nodes ...uint) *Deployment {
	t.Helper()
	dep, err := s.CreateDeployment(&Deployment{Name: name, NodeID: nodes[0], NodeIDs: string(mustJSON(nodes)), State: state})
	if err != nil {
		t.Fatal(err)
	}
	return dep
}

// recoveryInstance places an instance of dep on node in state; a follower
// rank is headless.
func recoveryInstance(t *testing.T, s *Store, dep *Deployment, node uint, uuid, state string, headless bool) {
	t.Helper()
	if _, err := s.CreateInstance(&Instance{UUID: uuid, DeploymentID: dep.ID, NodeID: node, State: state, Headless: headless}); err != nil {
		t.Fatal(err)
	}
}

// What the recovery rule reads is every active deployment with a failed
// leader, all of its instances (followers and those in any state too), and
// the UUIDs of the nodes it lists that exist; not a deployment whose only
// failed instance is a follower, a stopped one, nor one with nothing failed.
// The counts the rule returns land on their nodes as RecoverableInstances,
// apart from the active instances, and a node with only recoverable ones
// runs work. Without a rule nothing more is read and nothing is counted.
func TestNodeFleetWorkReadsWhatTheRecoveryRuleNeeds(t *testing.T) {
	s := newTestStore(t)
	home := newHoldNode(t, s, "recover-home").row()
	peer := newHoldNode(t, s, "recover-peer").row()
	other := newHoldNode(t, s, "recover-other").row()
	const gone = 999 // listed, but no such node

	failed := recoveryDeployment(t, s, "failed-leader", DeployActive, home.ID, peer.ID, gone)
	recoveryInstance(t, s, failed, home.ID, "leader-failed", proto.InstFailed, false)
	recoveryInstance(t, s, failed, peer.ID, "follower-removing", proto.InstRemoving, true)
	recoveryInstance(t, s, failed, peer.ID, "replica-running", proto.InstRunning, false)
	follower := recoveryDeployment(t, s, "failed-follower", DeployActive, other.ID)
	recoveryInstance(t, s, follower, other.ID, "follower-failed", proto.InstFailed, true)
	stopped := recoveryDeployment(t, s, "stopped", DeployStopped, other.ID)
	recoveryInstance(t, s, stopped, other.ID, "stopped-failed", proto.InstFailed, false)
	healthy := recoveryDeployment(t, s, "healthy", DeployActive, other.ID)
	recoveryInstance(t, s, healthy, other.ID, "healthy-running", proto.InstRunning, false)

	var read []RecoveryRows
	count := func(rows RecoveryRows) map[uint]int {
		read = append(read, rows)
		return map[uint]int{home.ID: 2, gone: 1}
	}
	got, err := s.NodeFleetWork(context.Background(), count)
	if err != nil {
		t.Fatal(err)
	}
	if len(read) != 1 {
		t.Fatalf("the rule was called %d times", len(read))
	}
	rows := read[0]
	if len(rows.Deployments) != 1 || rows.Deployments[0].ID != failed.ID || rows.Deployments[0].State != DeployActive || rows.Deployments[0].NodeIDs != failed.NodeIDs {
		t.Fatalf("deployments = %+v", rows.Deployments)
	}
	var uuids []string
	for _, inst := range rows.Instances {
		uuids = append(uuids, inst.UUID)
		if inst.DeploymentID != failed.ID {
			t.Fatalf("instance %s of deployment %d", inst.UUID, inst.DeploymentID)
		}
		if inst.UUID == "follower-removing" && !inst.Headless {
			t.Fatalf("the follower reads as a leader: %+v", inst)
		}
	}
	slices.Sort(uuids)
	if !slices.Equal(uuids, []string{"follower-removing", "leader-failed", "replica-running"}) {
		t.Fatalf("instances = %v", uuids)
	}
	if len(rows.NodeUUIDs) != 2 || rows.NodeUUIDs[home.ID] != home.UUID || rows.NodeUUIDs[peer.ID] != peer.UUID {
		t.Fatalf("node UUIDs = %v", rows.NodeUUIDs)
	}

	work := map[uint]NodeWork{}
	for _, w := range got {
		work[w.ID] = w
	}
	if len(got) != 3 {
		t.Fatalf("fleet = %+v", got)
	}
	if w := work[home.ID]; w.ActiveInstances != 0 || w.RecoverableInstances != 2 || !w.Working() {
		t.Fatalf("home = %+v", w)
	}
	if w := work[peer.ID]; w.ActiveInstances != 2 || w.RecoverableInstances != 0 || !w.Working() {
		t.Fatalf("peer = %+v", w)
	}
	if w := work[other.ID]; w.ActiveInstances != 1 || w.RecoverableInstances != 0 {
		t.Fatalf("other = %+v", w)
	}

	plain, err := s.NodeFleetWork(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range plain {
		if w.RecoverableInstances != 0 || w.ActiveInstances != work[w.ID].ActiveInstances {
			t.Fatalf("without a rule: %+v", w)
		}
	}
	if (NodeWork{}).Working() {
		t.Fatal("a node without instances runs work")
	}

	// With no active deployment failed the rule reads no rows at all.
	if err := s.SetInstanceState("leader-failed", proto.InstRemoving, "retired"); err != nil {
		t.Fatal(err)
	}
	read = nil
	if _, err := s.NodeFleetWork(context.Background(), count); err != nil {
		t.Fatal(err)
	}
	if len(read) != 1 || len(read[0].Deployments) != 0 || len(read[0].Instances) != 0 || len(read[0].NodeUUIDs) != 0 {
		t.Fatalf("rows without a failure = %+v", read)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.NodeFleetWork(ctx, count); err == nil {
		t.Fatal("a cancelled read succeeded")
	}
	if _, err := s.busyNodes(ctx, count); err == nil {
		t.Fatal("a cancelled busy read succeeded")
	}
}

// The busy set holds the nodes with an active instance and those the rule
// counts a recoverable instance on; a count of 0, and an instance placed on
// no node, add nothing.
func TestBusyNodesCountRecoverableWork(t *testing.T) {
	s := newTestStore(t)
	running := newHoldNode(t, s, "busy-running").row()
	failed := newHoldNode(t, s, "busy-failed").row()
	spent := newHoldNode(t, s, "busy-spent").row()
	dep := recoveryDeployment(t, s, "busy", DeployActive, running.ID, failed.ID, spent.ID)
	recoveryInstance(t, s, dep, running.ID, "busy-1", proto.InstRunning, false)
	recoveryInstance(t, s, dep, failed.ID, "busy-2", proto.InstFailed, false)
	recoveryInstance(t, s, dep, spent.ID, "busy-3", proto.InstFailed, false)
	busy, err := s.busyNodes(context.Background(), func(rows RecoveryRows) map[uint]int {
		if len(rows.Instances) != 3 {
			t.Errorf("rows = %+v", rows.Instances)
		}
		return map[uint]int{failed.ID: 1, spent.ID: 0, 0: 1}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(busy) != 2 || !busy[running.ID] || !busy[failed.ID] {
		t.Fatalf("busy = %v", busy)
	}
	busy, err = s.busyNodes(context.Background(), nil)
	if err != nil || len(busy) != 1 || !busy[running.ID] {
		t.Fatalf("busy without a rule = %v, %v", busy, err)
	}
}

// fakeRecoverable is a recovery rule a test sets the answer of.
type fakeRecoverable struct {
	mu     sync.Mutex
	counts map[uint]int
}

func (f *fakeRecoverable) set(counts map[uint]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts = counts
}

func (f *fakeRecoverable) count(RecoveryRows) map[uint]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counts
}

// A replica that fails and may be recovered in place keeps its node at work:
// neither its failure nor its recovery is announced. The node is announced
// once the recovery can no longer happen, after the write that ends it, and,
// when no instance event marks that moment, within maxAge.
func TestNodeWorkWatchKeepsANodeBusyWhileItsReplicaMayRecover(t *testing.T) {
	s := newTestStore(t)
	n := newHoldNode(t, s, "watch-recover").row()
	dep := recoveryDeployment(t, s, "watch-recover", DeployActive, n.ID)
	next := fleetEvents(t, s)
	rule := &fakeRecoverable{}
	w := NewNodeWorkWatch(s, nil, time.Millisecond, time.Minute, rule.count)
	ctx := context.Background()
	now := time.Now()
	step := func(by time.Duration) []NodeFleetChange {
		t.Helper()
		now = now.Add(by)
		if err := w.refresh(ctx, now); err != nil {
			t.Fatal(err)
		}
		return next()
	}
	if err := w.Arm(ctx); err != nil {
		t.Fatal(err)
	}

	recoveryInstance(t, s, dep, n.ID, "first", proto.InstRunning, false)
	wantFleet(t, step(time.Second), NodeFleetChange{n.ID, NodeWorkChanged})

	rule.set(map[uint]int{n.ID: 1})
	if err := s.SetInstanceFailed("first", proto.RuntimeFailure{Code: proto.ErrorContainerExited}, "exited"); err != nil {
		t.Fatal(err)
	}
	wantFleet(t, step(time.Second)) // failed, but it may come back here

	rule.set(nil)
	recoveryInstance(t, s, dep, n.ID, "again", proto.InstStarting, false)
	wantFleet(t, step(time.Second)) // recovered: still at work

	rule.set(map[uint]int{n.ID: 1})
	if err := s.SetInstanceFailed("again", proto.RuntimeFailure{Code: proto.ErrorContainerExited}, "exited"); err != nil {
		t.Fatal(err)
	}
	wantFleet(t, step(time.Second))

	// The recovery can no longer happen, and nothing wrote an instance: the
	// watch sees it at its next read without one, maxAge after the last.
	rule.set(map[uint]int{n.ID: 0})
	wantFleet(t, step(30*time.Second))
	wantFleet(t, step(31*time.Second), NodeFleetChange{n.ID, NodeWorkChanged})
	wantFleet(t, step(time.Minute))
}
