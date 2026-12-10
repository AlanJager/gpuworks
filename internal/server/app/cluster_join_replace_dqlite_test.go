//go:build linux && dqlite

package app_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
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
