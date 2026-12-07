package cluster

import (
	"context"
	"errors"
	"fmt"
	"net"
)

// RaftProgress is what one database node answered about its own Raft
// progress (docs/adr/0109-member-serving-state.md decision 16). The values
// are the node's own at the moment it answered; none of them is the leader's
// unless the node is the leader.
type RaftProgress struct {
	// ID is the node that answered.
	ID uint64
	// State is "unavailable", "follower", "candidate" or "leader".
	State string
	Term  uint64
	// Leader is the leader this node knows; 0 when it knows none.
	Leader uint64
	// Commit is the highest entry this node knows to be committed, Stored
	// the last entry on its own disk and Applied the last entry applied to
	// its state machine.
	Commit, Stored, Applied uint64
}

// raftProgressWords is the answer's length: version, id, state, term,
// leader, commit, stored, applied.
const raftProgressWords = 8

var raftStates = []string{"unavailable", "follower", "candidate", "leader"}

// ErrRaftProgressUnusable is wrapped by an answer that is not this
// question's answer from the member asked: another node's, another version,
// or values that cannot be a node's own.
var ErrRaftProgressUnusable = errors.New("unusable raft progress answer")

// ReadRaftProgress asks the database node at address for its own Raft
// progress (CLUSTER format 3) on a connection of its own and checks that the
// answer is from the node id the caller expects. The dial must authenticate
// the member transport. A node that predates the question answers with a
// failure, returned as a *ClusterFailure; there is no fallback.
func ReadRaftProgress(ctx context.Context, address string, id uint64, dial func(context.Context, string) (net.Conn, error)) (RaftProgress, error) {
	if id == 0 {
		return RaftProgress{}, errors.New("raft progress requires the id of the member asked")
	}
	body, err := askCluster(ctx, address, dial, 3, 3, "raft progress")
	if err != nil {
		return RaftProgress{}, err
	}
	return decodeRaftProgress(body, id)
}

func decodeRaftProgress(body []byte, id uint64) (RaftProgress, error) {
	if len(body) != raftProgressWords*8 {
		return RaftProgress{}, fmt.Errorf("%w: %d bytes, want %d", ErrRaftProgressUnusable, len(body), raftProgressWords*8)
	}
	values := make([]uint64, raftProgressWords)
	offset := 0
	for i := range values {
		value, err := quorumProofWord(body, &offset)
		if err != nil {
			return RaftProgress{}, err
		}
		values[i] = value
	}
	if values[0] != 1 {
		return RaftProgress{}, fmt.Errorf("%w: version %d", ErrRaftProgressUnusable, values[0])
	}
	if values[1] != id {
		return RaftProgress{}, fmt.Errorf("%w: answered by node %d, not %d", ErrRaftProgressUnusable, values[1], id)
	}
	if values[2] >= uint64(len(raftStates)) {
		return RaftProgress{}, fmt.Errorf("%w: unknown state %d", ErrRaftProgressUnusable, values[2])
	}
	progress := RaftProgress{
		ID: values[1], State: raftStates[values[2]], Term: values[3], Leader: values[4],
		Commit: values[5], Stored: values[6], Applied: values[7],
	}
	if progress.Applied > progress.Commit {
		return RaftProgress{}, fmt.Errorf("%w: applied %d beyond its commit index %d", ErrRaftProgressUnusable, progress.Applied, progress.Commit)
	}
	return progress, nil
}
