package api

import (
	"net/url"

	"gpuworks.ai/gpuworks/internal/server/provider"
)

// enrollmentFilter is GET /kube/clusters's and GET /slurm/clusters's state
// filter: the provider.EnrollmentState values to keep (comma separated), all
// of them when absent. An account's state keeps nothing.
type enrollmentFilter map[string]bool

// enrollmentFilterOf reads state. The entry lists take the accounts' states
// too, which no entry is in, so the platforms page sends one filter to its
// accounts and to its entries and each lists what it has; any other value is
// refused rather than matching every entry.
func enrollmentFilterOf(values url.Values) (enrollmentFilter, error) {
	states := provider.EnrollmentStates()
	known := make([]string, 0, len(states)+2)
	for _, s := range states {
		known = append(known, string(s))
	}
	known = append(known, provider.AccountStates()...)
	set, err := listValuesOf(values, "state", known)
	return enrollmentFilter(set), err
}

// matches reports whether an entry in state is listed: the lists and the
// overview's count of stalled entries ask it.
func (f enrollmentFilter) matches(state provider.EnrollmentState) bool {
	return len(f) == 0 || f[string(state)]
}
