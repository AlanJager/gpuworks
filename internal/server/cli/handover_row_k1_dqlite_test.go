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
// leader's benchmark term (ADR 0124 decision 6), so when the term ends its
// load stops and the next term fails what the earlier one left running with
// BENCHMARK_SERVER_RESTARTED; it is not resumed, and what it recorded is
// kept. Just before the event an endless evaluation of the watched
// deployment, sent to the leader, is running; within three minutes of the
// new leader it must be failed with that code, and its points and curve
// samples must be at least those read at the last read before the event
// (storedEvaluation). It must not stay running, be driven on, nor be
// canceled. The check, or the event's cleanup, cancels it afterwards. An
// agent-origin evaluation (paused while the majority is lost, then carried
// on) is not in this row. The same recipe as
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
	cancel := func(t *testing.T) {
		if s, _, _ := state(); s == "running" || s == "pending" {
			if err := c.retrySetup(t.Logf, http.MethodPost, fmt.Sprintf("/api/v1/benchmarks/%d/cancel", run.ID), nil, 0, nil, time.Minute); err != nil {
				t.Logf("K1: cancel the evaluation %d: %v", run.ID, err)
			}
		}
	}
	// An event that fails before the rows are checked still stops it, so
	// its load does not run on into the next event.
	t.Cleanup(func() { cancel(t) })
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
		s, e, progress := state()
		if s == "running" {
			break
		}
		if s != "pending" && s != "" || time.Now().After(deadline) {
			t.Fatalf("K1: the evaluation is %s (%q), not running, before the event: %s", s, e, progress)
		}
	}
	// before is what the evaluation had recorded at the last read before the
	// event: the arm check is that read.
	var before storedEvaluation
	c.arm("K1", func() (string, error) {
		s, e, _ := state()
		if s != "running" {
			return "", fmt.Errorf("the evaluation %d is %s (%q)", run.ID, s, e)
		}
		stored, err := c.storedEvaluation(run.ID)
		if err != nil {
			return "", fmt.Errorf("read what the evaluation %d recorded: %w", run.ID, err)
		}
		before = stored
		return fmt.Sprintf("the evaluation %d sent to %s is running with %s", run.ID, leader.name, stored), nil
	})
	return func(t *testing.T) error {
		defer cancel(t)
		var last string
		for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(2 * time.Second) {
			s, e, progress := state()
			switch {
			case s == "failed" && e == store.BenchmarkErrorServerRestarted:
				after, err := c.storedEvaluation(run.ID)
				if err != nil {
					return fmt.Errorf("the evaluation ended %s (%s); read what it kept: %w", s, e, err)
				}
				if err := after.keeps(before); err != nil {
					return fmt.Errorf("the evaluation ended %s (%s) and lost what it had recorded before the event: %w", s, e, err)
				}
				t.Logf("K1: the evaluation ended %s (%s) and kept %s (before the event: %s)", s, e, after, before)
				return nil
			case s == "canceled" || s == "done" || s == "failed":
				// Endless, it cannot be done: a term that says so cut it short.
				return fmt.Errorf("the evaluation ended %s (%q), want failed with %s", s, e, store.BenchmarkErrorServerRestarted)
			case s == "running" && last != "" && progress != last:
				return fmt.Errorf("the evaluation is driven on after the event (progress %s, then %s), want failed with %s", last, progress, store.BenchmarkErrorServerRestarted)
			}
			if s == "running" {
				last = progress
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("the evaluation is still %s (%q) 3 minutes after the event, want failed with %s: %s", s, e, store.BenchmarkErrorServerRestarted, progress)
			}
		}
	}
}

// storedEvaluation is what an evaluation has recorded: its finished points
// (GET /api/v1/benchmarks/{id}) and each point's curve samples, running
// points included (GET /api/v1/benchmarks/{id}/curve).
type storedEvaluation struct {
	finished int
	// samples are the curve samples per point seq; last the time of each
	// point's latest sample.
	samples, last map[int]int64
}

func (e storedEvaluation) String() string {
	total := int64(0)
	for _, n := range e.samples {
		total += n
	}
	return fmt.Sprintf("%d finished points, %d points with %d curve samples", e.finished, len(e.samples), total)
}

// keeps reports how e lost anything before had recorded: fewer finished
// points, a point gone from the curve, or fewer samples on a point. A
// point's curve is compacted to half when it outgrows
// store.BenchmarkCurveMaxSamples, so on a point that was past half the cap
// before, at least half the cap and a latest sample no older count as kept.
func (e storedEvaluation) keeps(before storedEvaluation) error {
	if e.finished < before.finished {
		return fmt.Errorf("%d finished points, %d before", e.finished, before.finished)
	}
	half := int64(store.BenchmarkCurveMaxSamples / 2)
	for seq, n := range before.samples {
		got, ok := e.samples[seq]
		switch {
		case !ok:
			return fmt.Errorf("point %d had %d curve samples and is gone", seq, n)
		case got >= n:
		case n > half && got >= half && e.last[seq] >= before.last[seq]:
		default:
			return fmt.Errorf("point %d has %d curve samples, %d before", seq, got, n)
		}
	}
	return nil
}

func (c *handoverCluster) storedEvaluation(id uint) (storedEvaluation, error) {
	var run struct {
		Points []struct {
			Seq int `json:"seq"`
		} `json:"points"`
	}
	if err := c.try(http.MethodGet, fmt.Sprintf("/api/v1/benchmarks/%d", id), nil, http.StatusOK, &run); err != nil {
		return storedEvaluation{}, err
	}
	var curve struct {
		Points []struct {
			Seq     int `json:"seq"`
			Samples []struct {
				T int64 `json:"t"`
			} `json:"samples"`
		} `json:"points"`
	}
	if err := c.try(http.MethodGet, fmt.Sprintf("/api/v1/benchmarks/%d/curve", id), nil, http.StatusOK, &curve); err != nil {
		return storedEvaluation{}, err
	}
	out := storedEvaluation{finished: len(run.Points), samples: map[int]int64{}, last: map[int]int64{}}
	for _, p := range curve.Points {
		out.samples[p.Seq] = int64(len(p.Samples))
		for _, s := range p.Samples {
			out.last[p.Seq] = max(out.last[p.Seq], s.T)
		}
	}
	return out, nil
}
