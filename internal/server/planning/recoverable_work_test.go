package planning

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// portRefused is a failed attempt whose launch was refused for a taken host
// port, as the store records it.
func portRefused(row store.Instance) store.Instance {
	raw, _ := json.Marshal(proto.RuntimeFailure{Code: proto.ErrorEnginePortRefused, Phase: proto.PhaseContainerPrepare})
	row.RuntimeFailure = string(raw)
	return row
}

// A unit's failures are recoverable until its retry budget is spent: three
// charged failures give it up, port refusals are not charged, and a failure
// a later launch replaced is not recoverable whatever the budget.
//
//	go test ./internal/server/planning -run TestRecoverableStopsWhenTheRetryBudgetIsSpent
func TestRecoverableStopsWhenTheRetryBudgetIsSpent(t *testing.T) {
	at := func(m int) time.Time { return time.Date(2026, 12, 1, 10, m, 0, 0, time.UTC) }
	const key = "|[]"
	a := recoveryRow("a", key, proto.InstFailed, at(0), at(1))
	b := recoveryRow("b", key, proto.InstFailed, at(2), at(3))
	c := recoveryRow("c", key, proto.InstFailed, at(4), at(5))
	cases := []struct {
		name     string
		attempts []store.Instance
		others   []store.Instance
		max      int
		spent    bool
		want     []string
	}{
		{name: "one failure", attempts: []store.Instance{a}, max: UnitAttempts, want: []string{"a"}},
		{name: "two failures, the second the retry of the first", attempts: []store.Instance{a, b}, max: UnitAttempts, want: []string{"b"}},
		{name: "three failures spend the budget", attempts: []store.Instance{a, b, c}, max: UnitAttempts, spent: true, want: []string{}},
		{name: "a lower budget is spent sooner", attempts: []store.Instance{a, b}, max: 2, spent: true, want: []string{}},
		{name: "port refusals are not charged", attempts: []store.Instance{portRefused(a), portRefused(b), c}, max: UnitAttempts, want: []string{"c"}},
		{name: "a replaced failure is not recoverable",
			attempts: []store.Instance{a}, others: []store.Instance{recoveryRow("r", key, proto.InstRunning, at(2), at(2))},
			max: UnitAttempts, want: []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			insts := append(append([]store.Instance(nil), tc.attempts...), tc.others...)
			if exhausted := AttemptsExhausted(tc.attempts, tc.max); exhausted != tc.spent {
				t.Fatalf("exhausted = %v, want %v", exhausted, tc.spent)
			}
			got := uuidsOfRows(Recoverable(key, tc.attempts, insts, tc.max))
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("recoverable = %v, want %v", got, tc.want)
			}
		})
	}
}

// recoverableDeployment is an active pool deployment of replicas over nodes.
func recoverableDeployment(id uint, replicas int, nodes ...uint) *store.Deployment {
	raw, _ := json.Marshal(nodes)
	return &store.Deployment{ID: id, Name: fmt.Sprint("dep-", id), NodeID: nodes[0], NodeIDs: string(raw), Replicas: replicas, State: store.DeployActive}
}

// poolKey is the unit key of dep's pool replicas.
func poolKey(dep *store.Deployment) string {
	return DeploymentUnits(dep, nil, nil)[0].Key()
}

// placed is row on node of dep.
func placed(row store.Instance, dep *store.Deployment, node uint) store.Instance {
	row.DeploymentID, row.NodeID = dep.ID, node
	return row
}

// A deployment's failures are recoverable as its next reconcile pass finds
// them: while it is active, still has the replica, has budget left and no
// launch replaced them; a failure a scale-down left behind, one of a unit
// the placement no longer has, a stopped deployment and an unreadable
// placement recover nothing.
//
//	go test ./internal/server/planning -run TestRecoverableAttemptsAreThoseTheNextPassRecovers
func TestRecoverableAttemptsAreThoseTheNextPassRecovers(t *testing.T) {
	at := func(m int) time.Time { return time.Date(2026, 12, 1, 10, m, 0, 0, time.UTC) }
	uuids := map[uint]string{1: "node-1", 2: "node-2"}
	one := recoverableDeployment(1, 1, 1)
	key := poolKey(one)
	failed := placed(recoveryRow("f", key, proto.InstFailed, at(0), at(5)), one, 1)
	running := placed(recoveryRow("r", key, proto.InstRunning, at(0), at(0)), one, 2)
	cases := []struct {
		name  string
		dep   func() *store.Deployment
		insts []store.Instance
		want  []string
	}{
		{name: "its only replica failed", dep: func() *store.Deployment { return one }, insts: []store.Instance{failed}, want: []string{"f"}},
		{name: "two replicas, one failed", dep: func() *store.Deployment { return recoverableDeployment(1, 2, 1, 2) },
			insts: []store.Instance{failed, running}, want: []string{"f"}},
		{name: "a scale-down took the failed replica", dep: func() *store.Deployment { return recoverableDeployment(1, 1, 1, 2) },
			insts: []store.Instance{failed, running}, want: []string{}},
		{name: "recovered", dep: func() *store.Deployment { return one },
			insts: []store.Instance{failed, placed(recoveryRow("again", key, proto.InstRunning, at(6), at(6)), one, 1)}, want: []string{}},
		{name: "a unit the placement no longer has", dep: func() *store.Deployment { return one },
			insts: []store.Instance{placed(recoveryRow("stale", "prefill|[]", proto.InstFailed, at(0), at(5)), one, 1)}, want: []string{}},
		{name: "stopped", dep: func() *store.Deployment { d := *one; d.State = store.DeployStopped; return &d },
			insts: []store.Instance{failed}, want: []string{}},
		{name: "an unreadable placement", dep: func() *store.Deployment { d := *one; d.Placement = `{"pd": 3}`; return &d },
			insts: []store.Instance{failed}, want: []string{}},
		{name: "the budget spent", dep: func() *store.Deployment { return one },
			insts: []store.Instance{
				placed(recoveryRow("f1", key, proto.InstFailed, at(0), at(1)), one, 1),
				placed(recoveryRow("f2", key, proto.InstFailed, at(2), at(3)), one, 1),
				placed(recoveryRow("f3", key, proto.InstFailed, at(4), at(5)), one, 1)},
			want: []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := uuidsOfRows(RecoverableAttempts(tc.dep(), tc.insts, uuids, UnitAttempts))
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("recoverable = %v, want %v", got, tc.want)
			}
		})
	}
}
