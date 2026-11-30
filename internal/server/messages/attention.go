package messages

// The kinds of thing the overview's "needs attention" counts (GET
// /dashboard/attention). Each item names one kind, how many there are, and
// the list (with its filter) that lists exactly those; the console words it
// by the code.
const (
	// AttentionNodeOffline: compute nodes whose agent is not connected.
	AttentionNodeOffline = ErrorNodeOffline
	// AttentionGPUUnusable: cards that take no work (allocation state
	// unusable).
	AttentionGPUUnusable = "GPU_UNUSABLE"
	// AttentionDeploymentFailed: deployments whose state is failed.
	AttentionDeploymentFailed = "DEPLOYMENT_FAILED"
	// AttentionCloudAccountInvalid: platform accounts whose instances could
	// not be listed, one item per platform type.
	AttentionCloudAccountInvalid = "CLOUD_ACCOUNT_INVALID"
	// AttentionClusterEnrollmentStalled: Kubernetes or Slurm entries no node
	// has enrolled in for longer than provider.EnrollmentStalledAfter, one
	// item per kind of cluster.
	AttentionClusterEnrollmentStalled = "CLUSTER_ENROLLMENT_STALLED"
)
