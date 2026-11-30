package provider

import "time"

// EnrollmentState is where an externally connected cluster (a Kubernetes or a
// Slurm entry) stands: the one value the console shows and filters by, and
// the one the overview counts as needing attention. Every cluster kind takes
// it from Enrollment.State, so the same entry reads the same everywhere.
type EnrollmentState string

const (
	// EnrollmentRevoked: the entry's token was revoked.
	EnrollmentRevoked EnrollmentState = "revoked"
	// EnrollmentStalled: no node has enrolled for longer than
	// EnrollmentStalledAfter, and none is on its way.
	EnrollmentStalled EnrollmentState = "stalled"
	// EnrollmentPending: no node has enrolled yet.
	EnrollmentPending EnrollmentState = "pending"
	// EnrollmentActive: a node has enrolled.
	EnrollmentActive EnrollmentState = "active"
)

// EnrollmentStates are every state, in the order a filter lists them.
func EnrollmentStates() []EnrollmentState {
	return []EnrollmentState{EnrollmentActive, EnrollmentPending, EnrollmentStalled, EnrollmentRevoked}
}

// EnrollmentStalledAfter is how long an entry may wait for its first node
// before it is stalled. The administrator has to run the setup command first;
// then a Kubernetes cluster pulls the agent image and starts its DaemonSet,
// and a Slurm cluster waits for its health check to reach a node (one to one
// and a half check periods). One value for every kind: an entry that waits
// the same time is not stalled on one page and pending on another.
const EnrollmentStalledAfter = 10 * time.Minute

// Enrollment is what an entry knows of its own enrollment.
type Enrollment struct {
	CreatedAt time.Time
	// Enrolled: a node has enrolled and bound the entry to its cluster.
	Enrolled bool
	Revoked  bool
	// Joining: the server saw the setup run recently enough that its nodes
	// may still be on their way (a Slurm entry's health check). Such an
	// entry is not stalled however old it is.
	Joining bool
}

// Stalled reports whether the entry is stalled at now.
func (e Enrollment) Stalled(now time.Time) bool {
	return !e.Enrolled && !e.Revoked && !e.Joining && now.Sub(e.CreatedAt) > EnrollmentStalledAfter
}

// State is where the entry stands at now.
func (e Enrollment) State(now time.Time) EnrollmentState {
	switch {
	case e.Revoked:
		return EnrollmentRevoked
	case e.Stalled(now):
		return EnrollmentStalled
	case !e.Enrolled:
		return EnrollmentPending
	}
	return EnrollmentActive
}
