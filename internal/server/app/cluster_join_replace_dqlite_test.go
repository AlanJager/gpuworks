//go:build linux && dqlite

package app_test

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// readinessWatch polls members' readyz until stopped and keeps, per member,
// the longest time it answered anything but 200 without a break.
type readinessWatch struct {
	stop    context.CancelFunc
	done    chan struct{}
	mu      sync.Mutex
	longest map[string]time.Duration
	// refusals are the readyz refusal codes each member answered with.
	refusals map[string]map[string]int
}

func watchReadiness(members ...*servedMember) *readinessWatch {
	ctx, cancel := context.WithCancel(context.Background())
	w := &readinessWatch{stop: cancel, done: make(chan struct{}), longest: map[string]time.Duration{}, refusals: map[string]map[string]int{}}
	go func() {
		defer close(w.done)
		since := map[string]time.Time{}
		for ctx.Err() == nil {
			for _, m := range members {
				now := time.Now()
				status, refusal := readyAnswer(m)
				if refusal != "" {
					w.mu.Lock()
					if w.refusals[m.name] == nil {
						w.refusals[m.name] = map[string]int{}
					}
					w.refusals[m.name][refusal]++
					w.mu.Unlock()
				}
				if status == http.StatusOK {
					delete(since, m.name)
					continue
				}
				if since[m.name].IsZero() {
					since[m.name] = now
				}
				w.mu.Lock()
				w.longest[m.name] = max(w.longest[m.name], now.Sub(since[m.name]))
				w.mu.Unlock()
			}
			select {
			case <-ctx.Done():
			case <-time.After(250 * time.Millisecond):
			}
		}
	}()
	return w
}

// readyAnswer is m's readyz status and refusal code.
func readyAnswer(m *servedMember) (int, string) {
	response, err := (&http.Client{Timeout: 3 * time.Second}).Get(m.base() + "/api/v1/readyz")
	if err != nil {
		return 0, "no_answer"
	}
	response.Body.Close()
	return response.StatusCode, response.Header.Get(proto.RefusalHeader)
}

func (w *readinessWatch) end() map[string]time.Duration {
	w.stop()
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.longest
}

// joinedMembers reads the membership through the join's own database node.
func joinedMembers(t *testing.T, db *cluster.Database) []cluster.Member {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	members, err := db.Members(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return members
}

// GWKS-453: replacing a member by adding before removing has four members
// for a while. The fourth member's join waited for a voting role that the
// database does not give a fourth member and timed out, and while it was
// receiving its material files the three serving members took its 404s for
// refusals and stopped being ready for minutes. The join now completes with
// the fourth member as a spare beside three voters, and the three keep
// serving.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags dqlite,nosqlite3 -count=1 -run '^TestAFourthMemberJoinsAsASpareWhileTheOthersKeepServing$' ./internal/server/app
func TestAFourthMemberJoinsAsASpareWhileTheOthersKeepServing(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	seed, second, third := newServedMember(t, "seed", ports), newServedMember(t, "second", ports), newServedMember(t, "third", ports)
	seed.seed(t)
	formServedCluster(t, seed, second, third)

	fourth := newServedMember(t, "fourth", ports)
	watch := watchReadiness(seed, second, third)
	began := time.Now()
	session, observed := fourth.joinObserved(t, seed)
	took := time.Since(began)
	unready := watch.end()
	t.Cleanup(func() { _ = session.Close() })
	t.Logf("fourth member's join took %s and observed %+v; longest unready spells %v; readyz refusals %v", took, observed, unready, watch.refusals)

	if observed.Role != "spare" || observed.Voters != 3 || observed.FaultTolerant || !observed.MaterialsReady {
		t.Fatalf("the fourth member's join observed %+v, want a spare beside three voters with its materials", observed)
	}
	members := joinedMembers(t, session.Database())
	voters := 0
	for _, member := range members {
		if member.Role == "voter" {
			voters++
		}
	}
	if len(members) != 4 || voters != 3 || !slices.ContainsFunc(members, func(m cluster.Member) bool { return m.ID == observed.ID && m.Role == "spare" }) {
		t.Fatalf("membership after the fourth join: %+v", members)
	}
	// A proof renewal that misread the newcomer used to keep members
	// unready for minutes; a short spell is a renewal racing the join.
	for name, spell := range unready {
		if spell > 10*time.Second {
			t.Errorf("%s was not ready for %s without a break while the fourth member joined", name, spell)
		}
	}
}

// GWKS-453: a replacement is needed when a member is down, and the join
// probed every member and failed on the first that did not answer. The
// join now goes on past the stopped member, the leader promotes the new
// member in the stopped member's place, and the join completes as a voter
// in a set of three.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags dqlite,nosqlite3 -count=1 -run '^TestAMemberJoinsWhileAVoterIsDown$' ./internal/server/app
func TestAMemberJoinsWhileAVoterIsDown(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	seed, second, third := newServedMember(t, "seed", ports), newServedMember(t, "second", ports), newServedMember(t, "third", ports)
	seed.seed(t)
	formServedCluster(t, seed, second, third)

	third.stop(t)
	servedEventually(t, "seed ready with the third member down", 2*time.Minute, func() bool { return seed.ready() == http.StatusOK })

	replacement := newServedMember(t, "replacement", ports)
	session, observed := replacement.joinObserved(t, seed)
	t.Cleanup(func() { _ = session.Close() })
	t.Logf("replacement observed %+v", observed)
	if observed.Role != "voter" || observed.Voters < 3 || !observed.FaultTolerant {
		t.Fatalf("the replacement's join observed %+v, want a voter in a set of three", observed)
	}
}
