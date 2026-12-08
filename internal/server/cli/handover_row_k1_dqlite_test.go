//go:build linux && dqlite && hamatrix

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// benchmarkAcrossTheEvent is K1: a server-origin evaluation is driven in the
// leader's benchmark term (ADR 0124 decision 6), so when the term ends it
// either goes on under the next one or ends with a failure that says why
// (the next term fails what an earlier term left running); it must not stay
// running with nothing driving it, nor be canceled. Just before the event an
// endless evaluation of the watched deployment, sent to the leader, is
// running; within three minutes of the new leader it must have failed with
// BENCHMARK_SERVER_RESTARTED, or its progress must have moved. The check, or
// the event's cleanup, cancels it afterwards. The same recipe as
// TestAServerBenchmarkDoesNotOutliveTheMemberThatDroveIt, under every event
// this row runs for.
func (c *handoverCluster) benchmarkAcrossTheEvent(t *testing.T) func(t *testing.T) error {
	t.Helper()
	leader := c.leadership(t, nil, time.Minute)
	var run struct {
		ID uint `json:"id"`
	}
	body := map[string]any{
		"name": fmt.Sprintf("handover-k1-%d", time.Now().UnixNano()), "target_kind": "instance", "deployment_id": c.watched, "load_origin": "server",
		// An estimating run names no tokenizer file (GWKS-782 keeps an
		// uploaded tokenizer out of a matrix with member proofs).
		"tokenizer_source": "estimate", "allow_conflict": true,
		"dataset": map[string]any{"kind": "imported", "samples": []map[string]any{
			{"messages": []map[string]string{{"role": "user", "content": "say something short"}}, "output_tokens": 4},
		}},
		"mode":   "grid",
		"search": map[string]any{"concurrency": []int{1}, "requests_per_point_multiplier": 100000, "warmup_requests": 0},
	}
	if err := c.tryOn(leader, http.MethodPost, "/api/v1/benchmarks", body, http.StatusAccepted, &run); err != nil || run.ID == 0 {
		t.Fatalf("K1: start the evaluation on %s: %v (id %d)", leader.name, err, run.ID)
	}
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
	cancel := func(logf func(string, ...any)) {
		if s, _, _ := state(); s == "running" || s == "pending" {
			if err := c.retryUnavailable(http.MethodPost, fmt.Sprintf("/api/v1/benchmarks/%d/cancel", run.ID), nil, 0, nil, time.Minute); err != nil {
				logf("K1: cancel the evaluation %d: %v", run.ID, err)
			}
		}
	}
	// An event that fails before the rows are checked still stops it, so
	// its load does not run on into the next event.
	t.Cleanup(func() { cancel(t.Logf) })
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
		s, e, progress := state()
		if s == "running" {
			break
		}
		if s != "pending" && s != "" || time.Now().After(deadline) {
			t.Fatalf("K1: the evaluation is %s (%q), not running, before the event: %s", s, e, progress)
		}
	}
	c.arm("K1", func() (string, error) {
		s, e, _ := state()
		if s != "running" {
			return "", fmt.Errorf("the evaluation %d is %s (%q)", run.ID, s, e)
		}
		return fmt.Sprintf("the evaluation %d sent to %s is running", run.ID, leader.name), nil
	})
	return func(t *testing.T) error {
		defer cancel(t.Logf)
		var settled string
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
			s, e, progress := state()
			if s != "" {
				settled = progress
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("the evaluation could not be read after the event: %s", e)
			}
		}
		for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(2 * time.Second) {
			s, e, progress := state()
			switch {
			case s == "canceled" || s == "done" || s == "failed" && e != store.BenchmarkErrorServerRestarted:
				// Endless, it cannot be done: a term that says so cut it short.
				return fmt.Errorf("the evaluation ended %s (%q), want failed with %s, or driven on", s, e, store.BenchmarkErrorServerRestarted)
			case s == "failed":
				t.Logf("K1: the evaluation ended %s (%s)", s, e)
				return nil
			case s == "running" && progress != settled:
				t.Logf("K1: the evaluation is driven on after the event")
				return nil
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("the evaluation is still %s (%q) with its progress unchanged 3 minutes after the event: %s", s, e, progress)
			}
		}
	}
}
