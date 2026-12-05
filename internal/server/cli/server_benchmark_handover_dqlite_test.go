//go:build linux && dqlite && hamatrix

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// A server-origin evaluation is driven by the member that accepted it. When
// that member dies, the evaluation either goes on elsewhere or ends with a
// failure that says why, as a single server's start fails the runs its
// previous process drove (store.RecoverServerBenchmarkRuns). It must not stay
// running with nothing driving it.
//
// GWKS-719 is open: the run is driven by a goroutine in the accepting process
// only, and a clustered start does not fail the runs it finds (the recovery is
// a single server's startup step), so the run stays running with nothing
// driving it. ownerlessRunOpen keeps this test asserting that, and fails once
// the run ends or is driven again; the fix removes it.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags=dqlite,nosqlite3,hamatrix ./internal/server/cli -count=1 -timeout 40m -run '^TestAServerBenchmarkDoesNotOutliveTheMemberThatDroveIt$'
func TestAServerBenchmarkDoesNotOutliveTheMemberThatDroveIt(t *testing.T) {
	const ownerlessRunOpen = "GWKS-719"
	c := newHandoverCluster(t)
	model := c.handoverModel(t)
	watched, err := c.deploy(t, model, "handover-benchmark")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.settled(t, map[uint]int{watched: 1}, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	leader := c.leadership(t, nil, 3*time.Minute)
	// Sent to the leader itself, so the leader is the member that drives it.
	var run struct {
		ID uint `json:"id"`
	}
	body := map[string]any{
		"name": "handover-server-load", "target_kind": "instance", "deployment_id": watched, "load_origin": "server",
		// Imported samples run without a tokenizer (an estimating run names
		// no tokenizer file): the question here is who drives the run, not
		// which member holds an uploaded input. A random workload needs a
		// tokenizer file, and a run whose tokenizer_ref names a path outside
		// the managed benchmark-artifacts directory fails every member's
		// material proof today (GWKS-782); once that is fixed, the random
		// workload with an uploaded tokenizer can come back here.
		"tokenizer_source": "estimate", "allow_conflict": true,
		"dataset": map[string]any{"kind": "imported", "samples": []map[string]any{
			{"messages": []map[string]string{{"role": "user", "content": "say something short"}}, "output_tokens": 4},
		}},
		"mode":   "grid",
		"search": map[string]any{"concurrency": []int{1}, "requests_per_point_multiplier": 100000, "warmup_requests": 0},
	}
	if err := c.tryOn(leader, http.MethodPost, "/api/v1/benchmarks", body, http.StatusAccepted, &run); err != nil || run.ID == 0 {
		t.Fatalf("start the evaluation: %v (id %d)", err, run.ID)
	}
	// state is the run's state, error and progress document.
	state := func() (string, string, string) {
		var got struct {
			State    string          `json:"state"`
			Error    string          `json:"error"`
			Progress json.RawMessage `json:"progress"`
		}
		if err := c.try(http.MethodGet, fmt.Sprintf("/api/v1/benchmarks/%d", run.ID), nil, http.StatusOK, &got); err != nil {
			return "", err.Error(), ""
		}
		return got.State, got.Error, string(got.Progress)
	}
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
		s, e, progress := state()
		if s == "running" {
			break
		}
		if s != "pending" && s != "" || time.Now().After(deadline) {
			t.Fatalf("the evaluation is %s (%q), not running, before the event: %s", s, e, progress)
		}
	}

	c.kill(t, leader)
	c.leadership(t, c.followersOf(leader), 2*time.Minute)
	c.restart(t, leader)
	c.leadership(t, nil, 3*time.Minute)

	// Every member is back and one leads; the member that drove the run was
	// killed with it. Within three minutes the run must have ended, or its
	// progress must move (something drives it again).
	// The baseline is the progress the cluster reports once it answers.
	var settled string
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		s, e, progress := state()
		if s != "" {
			settled = progress
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the evaluation could not be read after the leadership came back: %s", e)
		}
	}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		s, e, progress := state()
		ended := s == "failed" || s == "done" || s == "canceled"
		driven := s == "running" && progress != settled
		if ownerlessRunOpen != "" && (ended || driven) {
			t.Fatalf("%s is open, but the evaluation is %s (%q, progress %s) after the member that drove it was killed: remove ownerlessRunOpen and its note", ownerlessRunOpen, s, e, progress)
		}
		if ended {
			t.Logf("the evaluation ended %s (%s)", s, e)
			return
		}
		if driven {
			t.Logf("the evaluation is driven again: %s", progress)
			return
		}
		if time.Now().After(deadline) {
			if ownerlessRunOpen != "" && s == "running" {
				t.Logf("%s: the evaluation is still running with its progress unchanged 3 minutes after the member that drove it was killed, every member back: %s", ownerlessRunOpen, progress)
				return
			}
			t.Fatalf("the evaluation is still %s (%q) with its progress unchanged 3 minutes after the member that drove it was killed, every member back: %s", s, e, progress)
		}
		time.Sleep(2 * time.Second)
	}
}
