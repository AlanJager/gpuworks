package pushstate

import (
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/store/pstate"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// bannersKind is the banners table: display only, every owner's banners
// shown above the console pages, never enforced.
var bannersKind = &tableKind{
	name:   extapi.KindBanners,
	class:  extapi.DisplayClass,
	access: accessApproved,
	owns: func(o *ownership, table extapi.Table) *extapi.WireError {
		t := table.(*extapi.BannersV1)
		for i, b := range t.Banners {
			for j, st := range b.Steps {
				if w := o.code("banners."+strconv.Itoa(i)+".steps."+strconv.Itoa(j)+".notice.code", b.ID, st.Notice); w != nil {
					return w
				}
			}
		}
		return nil
	},
	count: func(t extapi.Table) int { return len(t.(*extapi.BannersV1).Banners) },
	normalize: func(table extapi.Table) extapi.Table {
		t := table.(*extapi.BannersV1)
		out := &extapi.BannersV1{}
		for _, b := range t.Banners {
			banner := extapi.Banner{ID: b.ID, Audience: b.Audience}
			for _, s := range b.Steps {
				banner.Steps = append(banner.Steps, extapi.BannerStep{At: normTime(s.At), Hidden: s.Hidden, Severity: s.Severity, Notice: normNotice(s.Notice), Link: s.Link})
			}
			out.Banners = append(out.Banners, banner)
		}
		return out
	},
	entries: func(t extapi.Table) map[string]any {
		out := map[string]any{}
		for _, b := range t.(*extapi.BannersV1).Banners {
			out[b.ID] = b
		}
		return out
	},
	rows: func(owner string, table extapi.Table, keep func(string) bool, params paramRows, r *pstate.Rows) {
		t := table.(*extapi.BannersV1)
		for _, b := range t.Banners {
			if !keep(b.ID) {
				continue
			}
			r.Banners = append(r.Banners, pstate.Banner{Owner: owner, BannerID: b.ID, Audience: b.Audience})
			for i, s := range b.Steps {
				step := pstate.BannerStep{Owner: owner, BannerID: b.ID, Step: i, AtMS: atMS(s.At), Hidden: s.Hidden, Severity: s.Severity, Link: s.Link}
				if s.Notice != nil {
					step.NoticeCode = s.Notice.Code
				}
				r.BannerSteps = append(r.BannerSteps, step)
				params.add(b.ID, pstate.StepSlot(i), s.Notice)
			}
		}
	},
	empty: func() extapi.Table { return &extapi.BannersV1{} },
	load: func(r *pstate.Rows, l *loader) {
		bannerAt := map[[2]string]int{}
		for _, b := range r.Banners {
			if t, ok := l.table(b.Owner, extapi.KindBanners).(*extapi.BannersV1); ok {
				bannerAt[[2]string{b.Owner, b.BannerID}] = len(t.Banners)
				t.Banners = append(t.Banners, extapi.Banner{ID: b.BannerID, Audience: b.Audience})
			}
		}
		for _, s := range r.BannerSteps {
			t, ok := l.table(s.Owner, extapi.KindBanners).(*extapi.BannersV1)
			i, found := bannerAt[[2]string{s.Owner, s.BannerID}]
			if !ok || !found {
				continue
			}
			t.Banners[i].Steps = append(t.Banners[i].Steps, extapi.BannerStep{
				At: timeOf(s.AtMS), Hidden: s.Hidden, Severity: s.Severity, Link: s.Link,
				Notice: l.notice(s.Owner, extapi.KindBanners, s.BannerID, pstate.StepSlot(s.Step), s.NoticeCode),
			})
		}
	},
}
