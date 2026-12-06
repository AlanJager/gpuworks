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

	// ErrorClusterDatabaseCheckpointBusy: the database leader kept refusing
	// a statement ({statement}, its first word) because a checkpoint of its
	// write-ahead log was in progress; it was sent {attempts} times over
	// {waited_ms} ms, as long as the storage tier allows, and never ran.
	// Nothing was written; the request can be sent again.
	ErrorClusterDatabaseCheckpointBusy = "CLUSTER_DATABASE_CHECKPOINT_BUSY"
)
