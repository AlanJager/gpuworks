package pushstate

import (
	"sort"
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/store/pstate"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// nodeHoldsKind is the node holds table: a restriction that holds nodes
// out of scheduling, unioned over every owner (the owner first by id keeps
// its notice on a node two hold).
var nodeHoldsKind = &tableKind{
	name:   extapi.KindNodeHolds,
	class:  extapi.Restrict,
	access: accessApproved,
	owns: func(o *ownership, table extapi.Table) *extapi.WireError {
		t := table.(*extapi.NodeHoldsV1)
		for _, id := range sortedNodeIDs(t) {
			n := t.Nodes[id]
			if w := o.code("nodes."+id+".code", id, &n); w != nil {
				return w
			}
		}
		return nil
	},
	count: func(t extapi.Table) int { return len(t.(*extapi.NodeHoldsV1).Nodes) },
	normalize: func(table extapi.Table) extapi.Table {
		t := table.(*extapi.NodeHoldsV1)
		out := &extapi.NodeHoldsV1{}
		if len(t.Nodes) > 0 {
			out.Nodes = make(map[string]extapi.Notice, len(t.Nodes))
			for id, n := range t.Nodes {
				out.Nodes[id] = *normNotice(&n)
			}
		}
		return out
	},
	entries: func(t extapi.Table) map[string]any {
		out := map[string]any{}
		for id, n := range t.(*extapi.NodeHoldsV1).Nodes {
			out[id] = n
		}
		return out
	},
	rows: func(owner string, table extapi.Table, keep func(string) bool, params paramRows, r *pstate.Rows) {
		t := table.(*extapi.NodeHoldsV1)
		for _, id := range sortedNodeIDs(t) {
			if !keep(id) {
				continue
			}
			n := t.Nodes[id]
			v, _ := strconv.ParseInt(id, 10, 64)
			r.NodeHolds = append(r.NodeHolds, pstate.NodeHold{Owner: owner, NodeID: v, Code: n.Code})
			params.add(id, pstate.SlotNode, &n)
		}
	},
	empty: func() extapi.Table { return &extapi.NodeHoldsV1{} },
	load: func(r *pstate.Rows, l *loader) {
		for _, h := range r.NodeHolds {
			if t, ok := l.table(h.Owner, extapi.KindNodeHolds).(*extapi.NodeHoldsV1); ok {
				if t.Nodes == nil {
					t.Nodes = map[string]extapi.Notice{}
				}
				id := strconv.FormatInt(h.NodeID, 10)
				t.Nodes[id] = l.noticeValue(h.Owner, extapi.KindNodeHolds, id, pstate.SlotNode, h.Code)
			}
		}
	},
}

// sortedNodeIDs are the node ids t holds, sorted as strings.
func sortedNodeIDs(t *extapi.NodeHoldsV1) []string {
	ids := make([]string, 0, len(t.Nodes))
	for id := range t.Nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
