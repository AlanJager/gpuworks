//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// statusProgressRead asks the database node at address, which must be member
// id, for its own Raft progress over the member transport. Tests replace it.
var statusProgressRead = func(ctx context.Context, config *tls.Config, address string, id uint64) (cluster.RaftProgress, error) {
	return cluster.ReadRaftProgress(ctx, address, id, statusDatabaseDial(config, address))
}

// statusProgress is one member's answer to the Raft progress question
// (docs/adr/0109-member-serving-state.md decision 16): the node's own values
// and when the answer arrived, or why there is none. An unknown progress is
// never shown as zero.
type statusProgress struct {
	known      bool
	progress   cluster.RaftProgress
	observedAt time.Time
	// unknown says why the member's progress is not known.
	unknown string
}

// observeRaftProgress asks this member and every member whose database port
// probed open for its own Raft progress, one after the other, each bounded by
// timeout. It reads the membership the report already holds.
func (s *clusterStatus) observeRaftProgress(ctx context.Context, cfg Config, timeout time.Duration) {
	s.progress = make(map[uint64]statusProgress, len(s.members))
	databases := make(map[uint64]string, len(s.peers)+1)
	for _, peer := range s.peers {
		databases[peer.id] = peer.database
	}
	databases[s.id] = localListener(s.database)
	transport, transportErr := statusDatabaseTLS(cfg, *s)
	for _, member := range s.members {
		database, ok := databases[member.id]
		if !ok {
			database = "not observed"
		}
		switch {
		case member.address == "":
			s.progress[member.id] = statusProgress{unknown: "not asked: no database address"}
		case database != "open":
			s.progress[member.id] = statusProgress{unknown: "not asked: database " + database}
		case transportErr != nil:
			s.progress[member.id] = statusProgress{unknown: "not asked: " + transportErr.Error()}
		default:
			s.progress[member.id] = askStatusProgress(ctx, transport, member.address, member.id, timeout)
		}
	}
}

func askStatusProgress(ctx context.Context, transport *tls.Config, address string, id uint64, timeout time.Duration) statusProgress {
	if err := ctx.Err(); err != nil {
		return statusProgress{unknown: "not asked: " + err.Error()}
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	progress, err := statusProgressRead(callCtx, transport, address, id)
	observedAt := time.Now().UTC()
	if err == nil {
		return statusProgress{known: true, progress: progress, observedAt: observedAt}
	}
	var failure *cluster.ClusterFailure
	var netErr net.Error
	switch {
	case errors.As(err, &failure):
		// A database process that predates the question answers with the
		// failure for an unknown cluster format.
		return statusProgress{unknown: fmt.Sprintf("refused by the database process: code %d %s", failure.Code, failure.Message)}
	case errors.Is(err, cluster.ErrRaftProgressUnusable):
		return statusProgress{unknown: err.Error()}
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		return statusProgress{unknown: fmt.Sprintf("no answer within %s", timeout)}
	default:
		return statusProgress{unknown: "no answer: " + strings.ReplaceAll(err.Error(), "\n", "; ")}
	}
}

func (s clusterStatus) formatRaftProgress(b *strings.Builder) {
	fmt.Fprintln(b, "Raft progress:")
	for _, member := range s.members {
		p, ok := s.progress[member.id]
		if !ok {
			p = statusProgress{unknown: "not asked"}
		}
		if !p.known {
			fmt.Fprintf(b, "  %d %s unknown (%s)\n", member.id, member.address, p.unknown)
			continue
		}
		leader := "none"
		if p.progress.Leader != 0 {
			leader = fmt.Sprint(p.progress.Leader)
		}
		fmt.Fprintf(b, "  %d %s applied=%d stored=%d commit=%d term=%d state=%s leader=%s observed_at=%s\n",
			member.id, member.address, p.progress.Applied, p.progress.Stored, p.progress.Commit, p.progress.Term,
			p.progress.State, leader, p.observedAt.UTC().Format("2006-01-02T15:04:05.000Z07:00"))
	}
}
