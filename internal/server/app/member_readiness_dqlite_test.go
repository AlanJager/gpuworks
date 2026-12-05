//go:build linux && dqlite

package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// A member's readyz answers from memory (ADR 0109 decision 14): with its
// business read hung and its node's state whatever the last record left, it
// answers at once, in the order the decision gives, and never reaches the
// handler that would read for itself.
func TestMemberReadyzAnswersFromMemory(t *testing.T) {
	const bound = 50 * time.Millisecond
	base := time.Now()
	var at atomic.Int64
	now := func() time.Time { return base.Add(time.Duration(at.Load())) }
	var node atomic.Pointer[cluster.NodeLeader]
	node.Store(&cluster.NodeLeader{Known: true})
	var fail, hang atomic.Bool
	release := make(chan struct{})
	var calls atomic.Int32
	reads := newBusinessReadsProbe(func(ctx context.Context) error {
		calls.Add(1)
		if hang.Load() {
			// A read that waits on a majority, and does not return with
			// its context.
			<-release
		}
		if fail.Load() {
			return context.Canceled
		}
		return nil
	}, bound)
	reads.now = now
	f := &memberForward{refusals: newBusinessRefusals(), readiness: &memberReadiness{
		node:  func() cluster.NodeLeader { return *node.Load() },
		hold:  2 * time.Second,
		reads: reads,
		now:   now,
	}}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("readyz of a member whose reads run reached the handler that reads for itself")
	})
	readyz := func() (int, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		started := time.Now()
		f.serveReadiness(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil), next)
		if took := time.Since(started); took > 100*time.Millisecond {
			t.Errorf("readyz took %s", took)
		}
		return rec.Code, rec.Header().Get(businessRefusalHeader)
	}
	if !f.readiness.begin() {
		t.Fatal("no business reads")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.readiness.run(ctx) }()
	t.Cleanup(func() { cancel(); close(release); <-done })

	waitVerdict(t, reads, businessReadsReady)
	if code, refusal := readyz(); code != http.StatusOK || refusal != "" {
		t.Fatalf("ready member: %d %q", code, refusal)
	}

	// The node lost the majority: no_known_leader first, whatever the read.
	node.Store(&cluster.NodeLeader{Since: now(), NoMajority: true})
	if code, refusal := readyz(); code != http.StatusServiceUnavailable || refusal != refusalNoKnownLeader {
		t.Fatalf("node that lost the majority: %d %q", code, refusal)
	}
	// Without a leader within the hold it is not lost; past it, it is.
	node.Store(&cluster.NodeLeader{Since: now()})
	if code, _ := readyz(); code != http.StatusOK {
		t.Fatalf("node within the hold: %d", code)
	}
	at.Add(int64(2*time.Second + time.Millisecond))
	if code, refusal := readyz(); code != http.StatusServiceUnavailable || refusal != refusalNoKnownLeader {
		t.Fatalf("node past the hold: %d %q", code, refusal)
	}
	// A node that is no voter never decides: the read does.
	node.Store(&cluster.NodeLeader{Since: base, NonVoter: true})
	if code, refusal := readyz(); code != http.StatusOK || refusal != "" {
		t.Fatalf("non-voter: %d %q", code, refusal)
	}

	// A read hung on a majority: readyz answers at once, request_deadline
	// once the read in progress is past its bound on readyz's clock.
	node.Store(&cluster.NodeLeader{Known: true})
	hang.Store(true)
	for start := calls.Load(); calls.Load() == start; time.Sleep(time.Millisecond) {
	}
	at.Add(int64(bound + time.Millisecond))
	if code, refusal := readyz(); code != http.StatusServiceUnavailable || refusal != refusalRequestDeadline {
		t.Fatalf("hung read past its bound: %d %q", code, refusal)
	}
	// The lost node still comes first.
	node.Store(&cluster.NodeLeader{Since: now(), NoMajority: true})
	if code, refusal := readyz(); code != http.StatusServiceUnavailable || refusal != refusalNoKnownLeader {
		t.Fatalf("lost node with a hung read: %d %q", code, refusal)
	}
	node.Store(&cluster.NodeLeader{Known: true})

	// A failed read answers the API's own 503, without a code.
	fail.Store(true)
	hang.Store(false)
	release <- struct{}{}
	// Past the release, the next read that ends has failed.
	for reads.state() != businessReadsFailed || !reads.finishedOnce() {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(businessReadsGap + 100*time.Millisecond)
	if code, refusal := readyz(); code != http.StatusServiceUnavailable || refusal != "" {
		t.Fatalf("failed read: %d %q", code, refusal)
	}
}

// Until the member's reads run, readyz reads for itself through the handler
// behind, as a server that is no member does.
func TestMemberReadyzBeforeItsReadsRunReadsForItself(t *testing.T) {
	f := &memberForward{refusals: newBusinessRefusals(), readiness: &memberReadiness{
		node:  func() cluster.NodeLeader { return cluster.NodeLeader{Known: true} },
		hold:  2 * time.Second,
		reads: newBusinessReadsProbe(func(context.Context) error { return nil }, time.Second),
		now:   time.Now,
	}}
	var reached atomic.Bool
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Store(true)
		w.WriteHeader(http.StatusTeapot)
	})
	rec := httptest.NewRecorder()
	f.serveReadiness(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil), next)
	if !reached.Load() || rec.Code != http.StatusTeapot {
		t.Fatalf("readyz before the reads run: %d, reached %t", rec.Code, reached.Load())
	}
}
