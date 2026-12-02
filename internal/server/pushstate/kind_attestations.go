package pushstate

import (
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/store/pstate"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// attestationsKind is the attestations table: opaque, stored and relayed to
// the owner's publisher (State.Attestations), never interpreted; only the
// namespace authority pushes it.
var attestationsKind = &tableKind{
	name:   extapi.KindAttestations,
	class:  extapi.Opaque,
	access: accessAuthority,
	owns: func(o *ownership, table extapi.Table) *extapi.WireError {
		t := table.(*extapi.AttestationsV1)
		for i, a := range t.Attestations {
			if w := o.key("attestations."+strconv.Itoa(i)+".feature", a.Name, a.Feature); w != nil {
				return w
			}
		}
		return nil
	},
	count: func(t extapi.Table) int { return len(t.(*extapi.AttestationsV1).Attestations) },
	normalize: func(table extapi.Table) extapi.Table {
		t := table.(*extapi.AttestationsV1)
		out := &extapi.AttestationsV1{}
		for _, a := range t.Attestations {
			out.Attestations = append(out.Attestations, extapi.Attestation{Name: a.Name, Feature: a.Feature, Format: a.Format, Blob: append([]byte(nil), a.Blob...)})
		}
		return out
	},
	entries: func(t extapi.Table) map[string]any {
		out := map[string]any{}
		for _, a := range t.(*extapi.AttestationsV1).Attestations {
			out[a.Name] = a
		}
		return out
	},
	rows: func(owner string, table extapi.Table, keep func(string) bool, _ paramRows, r *pstate.Rows) {
		for _, a := range table.(*extapi.AttestationsV1).Attestations {
			if keep(a.Name) {
				r.Attestations = append(r.Attestations, pstate.Attestation{Owner: owner, Name: a.Name, Feature: a.Feature, Format: a.Format, Blob: a.Blob})
			}
		}
	},
	empty: func() extapi.Table { return &extapi.AttestationsV1{} },
	load: func(r *pstate.Rows, l *loader) {
		for _, a := range r.Attestations {
			if t, ok := l.table(a.Owner, extapi.KindAttestations).(*extapi.AttestationsV1); ok {
				t.Attestations = append(t.Attestations, extapi.Attestation{Name: a.Name, Feature: a.Feature, Format: a.Format, Blob: a.Blob})
			}
		}
	},
}
