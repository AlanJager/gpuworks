package messages

// Control-plane cluster product errors: what a member's own database process
// reports about itself.
const (
	// ErrorClusterDatabaseLocalWriteFailed: this member's database process
	// stopped because writing its log in {path} failed after the other members
	// had committed it; {available_bytes} of {total_bytes} were free on that
	// filesystem when the server read it (absent when it could not). The
	// service starts the member again and it catches up.
	ErrorClusterDatabaseLocalWriteFailed = "CLUSTER_DATABASE_LOCAL_WRITE_FAILED"
)
