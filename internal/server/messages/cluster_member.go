package messages

// Control-plane cluster product errors a member answers about its own
// serving state.
const (
	// ErrorClusterMemberNotReady: this member does not serve business now
	// (it is starting, has lost the majority, cannot reach the leader, or
	// has not checked its material yet), so the request was not processed
	// and can be sent again. No params: the refusal code in the
	// X-Gpuworks-Refusal header is a diagnostic for operators and may change
	// between versions (ADR 0109 decision 15).
	ErrorClusterMemberNotReady = "CLUSTER_MEMBER_NOT_READY"
)
