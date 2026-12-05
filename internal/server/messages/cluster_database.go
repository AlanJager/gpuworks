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
	// ErrorClusterLeadershipHandedOver: member {member} led the database
	// when it stopped and handed the leadership over to {leader} before its
	// database process stopped; {duration_ms} the handover took. Logged, not
	// returned.
	ErrorClusterLeadershipHandedOver = "CLUSTER_LEADERSHIP_HANDED_OVER"
	// ErrorClusterLeadershipHandoverSkipped: member {member} had nothing to
	// hand over when it stopped, for {reason}: not_leader (another member
	// leads, {leader} when its node knew which, for instance after the
	// upgrade's lead step) or no_other_voter (a single member). Logged, not
	// returned.
	ErrorClusterLeadershipHandoverSkipped = "CLUSTER_LEADERSHIP_HANDOVER_SKIPPED"
	// ErrorClusterLeadershipNotHandedOver: member {member} led the database
	// when it stopped and did not hand the leadership over, for {reason}:
	// node_unreachable (its own database node did not answer), refused (the
	// node did not start or finish the transfer), timed_out, no_successor
	// (the node stepped down but no other member was seen leading within the
	// bound). The other members elect a leader after their election timeout.
	// Logged, not returned.
	ErrorClusterLeadershipNotHandedOver = "CLUSTER_LEADERSHIP_NOT_HANDED_OVER"
)
