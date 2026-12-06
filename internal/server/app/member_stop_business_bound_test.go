//go:build linux && dqlite

package app

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// requestGeneration is a business generation that has drained once its
// requests have returned, as a real one waits for its HTTP requests.
type requestGeneration struct {
	stopping atomic.Bool
	requests sync.WaitGroup
}

func (g *requestGeneration) BeginStop()     { g.stopping.Store(true) }
func (g *requestGeneration) Stopping() bool { return g.stopping.Load() }
func (g *requestGeneration) Wait(ctx context.Context) error {
	drained := make(chan struct{})
	go func() { g.requests.Wait(); close(drained) }()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type memberStopRun struct {
	app        *App
	generation *requestGeneration
	// cancelled is when Run was cancelled; ended is when the request's
	// handler returned.
	cancelled, ended time.Time
	err              error
}

// stopMemberWithARequest runs a member whose business generation holds one
// streaming request, cancels Run while the request is open, and waits for
// Run. A request that ignores cancellation stays until release is closed.
func stopMemberWithARequest(t *testing.T, ignoresCancel bool, release <-chan struct{}) *memberStopRun {
	t.Helper()
	run := &memberStopRun{generation: &requestGeneration{}}
	entered := make(chan struct{})
	var ended atomic.Pointer[time.Time]
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer run.generation.requests.Done()
		defer func() { now := time.Now(); ended.Store(&now) }()
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(entered)
		if ignoresCancel {
			<-release
			return
		}
		<-r.Context().Done()
	})
	a := &App{cfg: Config{Addr: "127.0.0.1:0"}, http: &http.Server{Handler: handler}, ha: &memberRuntime{}, memberState: memberState{joinedClosed: true, legacyClosed: true}}
	run.app = a
	if err := a.retainClosedBusiness(run.generation); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for a.Addr() == "127.0.0.1:0" {
		if time.Now().After(deadline) {
			t.Fatal("the member's listener did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Counted before the request reaches the handler, so Wait cannot see a
	// generation without it.
	run.generation.requests.Add(1)
	go func() {
		response, err := http.Get("http://" + a.Addr() + "/v1/chat/completions")
		if err == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			response.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not reach the business generation")
	}
	run.cancelled = time.Now()
	cancel()
	select {
	case run.err = <-done:
	case <-time.After(memberBusinessStopTimeout + 10*time.Second):
		t.Fatal("Run did not return")
	}
	if at := ended.Load(); at != nil {
		run.ended = *at
	}
	return run
}

// The business generation's stop bound covers the listener's shutdown and
// then the usual 5 s, 10 s in all (ADR 0112, decision 4).
func TestMemberBusinessStopBoundCoversTheListenerShutdown(t *testing.T) {
	if memberHTTPShutdownTimeout != 5*time.Second || memberBusinessStopTimeout != 10*time.Second {
		t.Fatalf("listener shutdown %s, business stop %s", memberHTTPShutdownTimeout, memberBusinessStopTimeout)
	}
}

// A request still open when the member stops ends when the listener closes
// its connection; the generation then drains within its bound and Run
// returns nil, so the service ends inactive rather than failed.
func TestStoppingMemberDrainsBusinessAfterTheListenerClosesARequest(t *testing.T) {
	t.Parallel()
	run := stopMemberWithARequest(t, false, nil)
	t.Cleanup(func() { _ = run.app.Close() })
	if run.err != nil {
		t.Fatalf("Run = %v, want nil once the generation drained", run.err)
	}
	if run.ended.IsZero() || run.ended.Sub(run.cancelled) < memberHTTPShutdownTimeout {
		t.Fatalf("the request ended %s after the stop, before the listener's shutdown closed it", run.ended.Sub(run.cancelled))
	}
	if !run.generation.Stopping() || run.app.currentClosedBusiness() != nil {
		t.Fatal("the drained generation was not stopped and released")
	}
}

// A request that ignores cancellation keeps the generation past its bound:
// Run returns the stage's timeout (path A), and the generation stays with
// the App for Close.
func TestStoppingMemberReportsARequestThatIgnoresCancellation(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	run := stopMemberWithARequest(t, true, release)
	if run.err == nil || !errors.Is(run.err, context.DeadlineExceeded) || !strings.Contains(run.err.Error(), "stop joined business generation") {
		t.Fatalf("Run = %v, want the business generation's stop timeout", run.err)
	}
	if waited := time.Since(run.cancelled); waited < memberBusinessStopTimeout {
		t.Fatalf("Run gave up %s after the stop, before the %s bound", waited, memberBusinessStopTimeout)
	}
	if run.app.currentClosedBusiness() != run.generation {
		t.Fatal("the undrained generation was not kept for Close")
	}
	releaseOnce.Do(func() { close(release) })
	if err := run.app.Close(); err != nil {
		t.Fatalf("Close after the request returned: %v", err)
	}
	if run.app.currentClosedBusiness() != nil {
		t.Fatal("Close did not release the drained generation")
	}
}

// A member's stop gives up, for good, every wait for a database leader on its
// store, so a stopped member is refused a second Run in the same process
// rather than serving with a store that sends nothing; a member that never
// stopped runs as before.
func TestAStoppedMemberIsRefusedASecondRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "member.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	st, err := store.OpenReplicated(t.Context(), open(), open(), bus.New(), store.RuntimeBackend{})
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: Config{Addr: "127.0.0.1:0"}, store: st, ha: &memberRuntime{}, memberState: memberState{joinedClosed: true, legacyClosed: true}}
	st.BoundForStop(time.Now())
	if err := a.runClosedJoinedWithMaterialInterval(t.Context(), time.Minute); !errors.Is(err, errStoppedMemberRun) {
		t.Fatalf("a second Run of a stopped member returned %v, want it refused", err)
	}
	if a.lns != nil {
		t.Fatal("the refused Run bound listeners")
	}
}
