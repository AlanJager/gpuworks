package messages

// Control-plane cluster join: the joining member's material check, which the
// join repeats while material is still on its way (ADR 0095 decision 17).
// {stage} is the proof step the check stopped at (a lower_snake id), {source}
// the member whose material it was checking.
const (
	// ErrorClusterJoinMaterialsPending: the join ran out of time after
	// {waited_s} s while material of member {source} had still not arrived
	// at {stage}.
	ErrorClusterJoinMaterialsPending = "CLUSTER_JOIN_MATERIALS_PENDING"
	// ErrorClusterJoinMaterialsCheckPending: the join ran out of time after
	// {waited_s} s while its material check still waited at {stage}, a step
	// that names no source (too few members seen, nothing published yet, or
	// no answer).
	ErrorClusterJoinMaterialsCheckPending = "CLUSTER_JOIN_MATERIALS_CHECK_PENDING"
	// ErrorClusterJoinMaterialsNotReady: the joining member's material check
	// stopped at {stage} with an answer that waiting does not change.
	ErrorClusterJoinMaterialsNotReady = "CLUSTER_JOIN_MATERIALS_NOT_READY"
)
