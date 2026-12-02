package pushstate

import (
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/store/pstate"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// availabilityKind is the availability table: a grant, each feature key's
// row accepted only from the key's authority (the declaring publisher's
// authority_id for gate:authority, the declaring package for gate:self),
// which narrows to its down access once its owner has been down past its
// grace.
var availabilityKind = &tableKind{
	name:      extapi.KindAvailability,
	class:     extapi.Grant,
	access:    accessByRow,
	owns:      ownsAvailability,
	count:     func(t extapi.Table) int { return len(t.(*extapi.AvailabilityV1).Rows) },
	normalize: normalizeAvailability,
	entries: func(t extapi.Table) map[string]any {
		out := map[string]any{}
		for _, r := range t.(*extapi.AvailabilityV1).Rows {
			out[r.Feature] = r
		}
		return out
	},
	rows:  availabilityRows,
	empty: func() extapi.Table { return &extapi.AvailabilityV1{} },
	load:  loadAvailability,
}

func ownsAvailability(o *ownership, table extapi.Table) *extapi.WireError {
	t := table.(*extapi.AvailabilityV1)
	for i, r := range t.Rows {
		at := "rows." + strconv.Itoa(i)
		if w := o.key(at+".feature", r.Feature, r.Feature); w != nil {
			return w
		}
		for j, st := range r.Steps {
			if w := o.code(at+".steps."+strconv.Itoa(j)+".notice.code", r.Feature, st.Notice); w != nil {
				return w
			}
		}
	}
	return nil
}

func normalizeAvailability(table extapi.Table) extapi.Table {
	t := table.(*extapi.AvailabilityV1)
	out := &extapi.AvailabilityV1{DownGraceS: t.DownGraceS}
	for _, r := range t.Rows {
		row := extapi.AvailabilityRow{Feature: r.Feature, DownAccess: r.DownAccess}
		for _, s := range r.Steps {
			step := extapi.AvailabilityStep{At: normTime(s.At), Access: s.Access, Notice: normNotice(s.Notice), Link: s.Link}
			for _, l := range s.Limits {
				limit := extapi.Limit{Dim: l.Dim, Unlimited: l.Unlimited}
				if l.Max != nil {
					v := *l.Max
					limit.Max = &v
				}
				step.Limits = append(step.Limits, limit)
			}
			row.Steps = append(row.Steps, step)
		}
		out.Rows = append(out.Rows, row)
	}
	return out
}

func availabilityRows(owner string, table extapi.Table, keep func(string) bool, params paramRows, r *pstate.Rows) {
	t := table.(*extapi.AvailabilityV1)
	r.Availability = []pstate.AvailabilityTable{{Owner: owner, DownGraceS: t.DownGraceS}}
	for _, row := range t.Rows {
		if !keep(row.Feature) {
			continue
		}
		r.AvailabilityRows = append(r.AvailabilityRows, pstate.AvailabilityRow{Owner: owner, Feature: row.Feature, DownAccess: row.DownAccess})
		for i, s := range row.Steps {
			step := pstate.AvailabilityStep{Owner: owner, Feature: row.Feature, Step: i, AtMS: atMS(s.At), Access: s.Access, Link: s.Link}
			if s.Notice != nil {
				step.NoticeCode = s.Notice.Code
			}
			r.AvailabilitySteps = append(r.AvailabilitySteps, step)
			params.add(row.Feature, pstate.StepSlot(i), s.Notice)
			for _, l := range s.Limits {
				limit := pstate.AvailabilityLimit{Owner: owner, Feature: row.Feature, Step: i, Dim: l.Dim, Unlimited: l.Unlimited}
				if l.Max != nil {
					limit.Max = *l.Max
				}
				r.AvailabilityLimits = append(r.AvailabilityLimits, limit)
			}
		}
	}
}

func loadAvailability(r *pstate.Rows, l *loader) {
	avail := func(owner string) *extapi.AvailabilityV1 {
		t, _ := l.table(owner, extapi.KindAvailability).(*extapi.AvailabilityV1)
		return t
	}
	for _, h := range r.Availability {
		if t := avail(h.Owner); t != nil {
			t.DownGraceS = h.DownGraceS
		}
	}
	rowAt := map[[2]string]int{}
	for _, row := range r.AvailabilityRows {
		if t := avail(row.Owner); t != nil {
			rowAt[[2]string{row.Owner, row.Feature}] = len(t.Rows)
			t.Rows = append(t.Rows, extapi.AvailabilityRow{Feature: row.Feature, DownAccess: row.DownAccess})
		}
	}
	for _, s := range r.AvailabilitySteps {
		t, i, ok := avail(s.Owner), 0, false
		if t != nil {
			i, ok = rowAt[[2]string{s.Owner, s.Feature}]
		}
		if !ok {
			continue
		}
		t.Rows[i].Steps = append(t.Rows[i].Steps, extapi.AvailabilityStep{
			At: timeOf(s.AtMS), Access: s.Access, Link: s.Link,
			Notice: l.notice(s.Owner, extapi.KindAvailability, s.Feature, pstate.StepSlot(s.Step), s.NoticeCode),
		})
	}
	for _, lim := range r.AvailabilityLimits {
		t, i, ok := avail(lim.Owner), 0, false
		if t != nil {
			i, ok = rowAt[[2]string{lim.Owner, lim.Feature}]
		}
		if !ok || lim.Step >= len(t.Rows[i].Steps) {
			continue
		}
		limit := extapi.Limit{Dim: lim.Dim, Unlimited: lim.Unlimited}
		if !lim.Unlimited {
			v := lim.Max
			limit.Max = &v
		}
		st := &t.Rows[i].Steps[lim.Step]
		st.Limits = append(st.Limits, limit)
	}
}
