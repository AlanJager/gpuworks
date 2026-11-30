package api

import (
	"net/url"

	"gpuworks.ai/gpuworks/internal/server/provider"
)

// enrollmentFilter is GET /kube/clusters's and GET /slurm/clusters's state
// filter: the provider.EnrollmentState values to keep (comma separated), all
// of them when absent.
type enrollmentFilter map[string]bool

// enrollmentFilterOf reads state; a value that is no enrollment state is
// refused rather than matching every entry.
func enrollmentFilterOf(values url.Values) (enrollmentFilter, error) {
	states := provider.EnrollmentStates()
	known := make([]string, 0, len(states))
	for _, s := range states {
		known = append(known, string(s))
	}
	set, err := listValuesOf(values, "state", known)
	return enrollmentFilter(set), err
}

// matches reports whether an entry in state is listed: the lists and the
// overview's count of stalled entries ask it.
func (f enrollmentFilter) matches(state provider.EnrollmentState) bool {
	return len(f) == 0 || f[string(state)]
}
