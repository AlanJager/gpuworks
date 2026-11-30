package messages

// The kinds of thing the overview's "needs attention" counts (GET
// /dashboard/attention). Each item names one kind, how many there are, and
// the list (with its filter) that lists exactly those; the console words it
// by the code.
const (
	// AttentionNodeOffline: compute nodes whose agent is not connected. Its
	// wire value is the failure code's ("node is offline"), so a client that
	// knows one message reads both; the category is stated here on its own.
	AttentionNodeOffline = "NODE_OFFLINE"
	// AttentionGPUUnusable: cards that take no work (allocation state
	// unusable).
	AttentionGPUUnusable = "GPU_UNUSABLE"
	// AttentionDeploymentFailed: deployments whose state is failed.
	AttentionDeploymentFailed = "DEPLOYMENT_FAILED"
	// AttentionCloudAccountInvalid: platform accounts whose instances could
	// not be listed, one item per platform type.
	AttentionCloudAccountInvalid = "CLOUD_ACCOUNT_INVALID"
	// AttentionClusterEnrollmentStalled: rows of the external platforms
	// page with a Kubernetes or Slurm entry no node has enrolled in for
	// longer than provider.EnrollmentStalledAfter: the accounts such an
	// entry was connected from, and the entries connected on their own.
	AttentionClusterEnrollmentStalled = "CLUSTER_ENROLLMENT_STALLED"
)
