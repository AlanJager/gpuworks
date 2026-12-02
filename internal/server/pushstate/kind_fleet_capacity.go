package pushstate

import (
	"gpuworks.ai/gpuworks/internal/server/store/pstate"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// fleetCapacityKind is the fleet capacity table: a privileged restriction
// whose caps combine by the tighter, with the kept nodes of every owner
// unioned; the core selects which nodes fit (capacity.go).
var fleetCapacityKind = &tableKind{
	name:   extapi.KindFleetCapacity,
	class:  extapi.Restrict,
	access: accessGranted,
	owns: func(o *ownership, table extapi.Table) *extapi.WireError {
		t := table.(*extapi.FleetCapacityV1)
		for _, f := range []struct {
			field  string
			notice *extapi.Notice
		}{{"refuse_node", &t.RefuseNode}, {"refuse_card", &t.RefuseCard}, {"hold", &t.Hold}} {
			if w := o.code(f.field+".code", "", f.notice); w != nil {
				return w
			}
		}
		return nil
	},
	count: func(extapi.Table) int { return 1 },
	normalize: func(table extapi.Table) extapi.Table {
		t := table.(*extapi.FleetCapacityV1)
		out := &extapi.FleetCapacityV1{Select: t.Select, RefuseNode: *normNotice(&t.RefuseNode), RefuseCard: *normNotice(&t.RefuseCard), Hold: *normNotice(&t.Hold)}
		for _, s := range t.Steps {
			out.Steps = append(out.Steps, extapi.CapacityStep{At: normTime(s.At), MaxNodesWithCards: copyInt(s.MaxNodesWithCards), MaxCards: copyInt(s.MaxCards)})
		}
		if len(t.Keep) > 0 {
			out.Keep = append([]int64(nil), t.Keep...)
		}
		return out
	},
	entries: func(t extapi.Table) map[string]any { return map[string]any{wholeTable: *t.(*extapi.FleetCapacityV1)} },
	whole:   true,
	rows: func(owner string, table extapi.Table, _ func(string) bool, params paramRows, r *pstate.Rows) {
		t := table.(*extapi.FleetCapacityV1)
		r.FleetCapacity = []pstate.FleetCapacity{{Owner: owner, Select: t.Select, RefuseNodeCode: t.RefuseNode.Code, RefuseCardCode: t.RefuseCard.Code, HoldCode: t.Hold.Code}}
		params.add(wholeTable, pstate.SlotRefuseNode, &t.RefuseNode)
		params.add(wholeTable, pstate.SlotRefuseCard, &t.RefuseCard)
		params.add(wholeTable, pstate.SlotHold, &t.Hold)
		for i, s := range t.Steps {
			r.CapacitySteps = append(r.CapacitySteps, pstate.CapacityStep{Owner: owner, Step: i, AtMS: atMS(s.At), MaxNodesWithCards: copyInt(s.MaxNodesWithCards), MaxCards: copyInt(s.MaxCards)})
		}
		for _, id := range t.Keep {
			r.CapacityKeep = append(r.CapacityKeep, pstate.CapacityKeep{Owner: owner, NodeID: id})
		}
	},
	empty: func() extapi.Table { return &extapi.FleetCapacityV1{} },
	load: func(r *pstate.Rows, l *loader) {
		capacity := func(owner string) (*extapi.FleetCapacityV1, bool) {
			t, ok := l.table(owner, extapi.KindFleetCapacity).(*extapi.FleetCapacityV1)
			return t, ok
		}
		for _, f := range r.FleetCapacity {
			if t, ok := capacity(f.Owner); ok {
				t.Select = f.Select
				t.RefuseNode = l.noticeValue(f.Owner, extapi.KindFleetCapacity, wholeTable, pstate.SlotRefuseNode, f.RefuseNodeCode)
				t.RefuseCard = l.noticeValue(f.Owner, extapi.KindFleetCapacity, wholeTable, pstate.SlotRefuseCard, f.RefuseCardCode)
				t.Hold = l.noticeValue(f.Owner, extapi.KindFleetCapacity, wholeTable, pstate.SlotHold, f.HoldCode)
			}
		}
		for _, s := range r.CapacitySteps {
			if t, ok := capacity(s.Owner); ok {
				t.Steps = append(t.Steps, extapi.CapacityStep{At: timeOf(s.AtMS), MaxNodesWithCards: copyInt(s.MaxNodesWithCards), MaxCards: copyInt(s.MaxCards)})
			}
		}
		for _, k := range r.CapacityKeep {
			if t, ok := capacity(k.Owner); ok {
				t.Keep = append(t.Keep, k.NodeID)
			}
		}
	},
}
