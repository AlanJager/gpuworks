package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// cancelBenchmark ends run id and stops what its state had started: nothing
// for a queued run, the server's execution for a server-origin one, the
// agent's for one measured from a node. It decides from the state the store
// ended the run from; a run that ended already is answered as it is, with
// no event and nothing to stop.
func (a *apiHandlers) cancelBenchmark(w http.ResponseWriter, r *http.Request) {
	id := parseUint(chi.URLParam(r, "id"))
	tenant := a.inTenant(r)
	run, err := tenant.GetBenchmarkRun(id)
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	from, err := tenant.CancelBenchmarkRun(a.audit(r), id, "canceled by user")
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, 404, err)
		return
	}
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if from == "" {
		ended, err := tenant.GetBenchmarkRun(id)
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, err)
			return
		}
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		out, err := a.oneBenchmarkDTO(ended, false)
		if err != nil {
			writeErr(w, 500, err)
			return
		}
		writeJSON(w, 200, out)
		return
	}
	var stopErr error
	switch {
	case from == "queued":
		// Nothing executes a queued run: canceling it is the write alone.
	case run.LoadOrigin == "server":
		stopErr = a.cancelServerBenchmark(id)
	default:
		stopErr = a.cancelAgentBenchmark(r.Context(), run.LoadOrigin, id)
		// A full desired-state sync excludes the now-terminal run. It is the
		// reconnect/fallback convergence path in addition to the acknowledged
		// cancellation RPC used for an online agent.
		if a.d.NodeSync != nil {
			// The acknowledged RPC determines whether execution stopped. This
			// best-effort full sync preserves desired-state convergence if the
			// session disconnects immediately after acknowledging cancellation.
			_ = a.d.NodeSync.SyncNode(run.LoadOrigin)
		}
	}
	updated, getErr := tenant.GetBenchmarkRun(id)
	if getErr != nil {
		writeErr(w, 500, getErr)
		return
	}
	if stopErr != nil {
		writeProductError(
			w,
			http.StatusServiceUnavailable,
			ErrorBenchmarkCancelUnconfirmed,
			fmt.Sprintf("benchmark %d was marked canceled, but execution stop was not confirmed: %v", id, stopErr),
			map[string]any{"run_id": id, "detail": stopErr.Error()},
		)
		return
	}
	out, err := a.oneBenchmarkDTO(updated, false)
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, out)
}

func (a *apiHandlers) cancelServerBenchmark(id uint) error {
	if a.d.Benchmarks.Executions == nil {
		return nil
	}
	return a.d.Benchmarks.Executions.Cancel(id)
}

func (a *apiHandlers) cancelAgentBenchmark(parent context.Context, nodeUUID string, id uint) error {
	if a.d.CallNode == nil {
		return errors.New("agent cancellation RPC unavailable")
	}
	ctx, cancel := context.WithTimeout(parent, benchexec.CancelTimeout)
	defer cancel()
	raw, err := a.d.CallNode(ctx, nodeUUID, proto.RPCBenchCancel, proto.BenchmarkCancelParams{ID: id})
	if err != nil {
		return fmt.Errorf("agent %s: %w", nodeUUID, err)
	}
	var result proto.BenchmarkCancelResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("agent %s returned invalid cancellation acknowledgement: %w", nodeUUID, err)
	}
	if result.ID != id || result.State != "canceled" || result.Running {
		return fmt.Errorf("agent %s returned an invalid cancellation acknowledgement for benchmark %d", nodeUUID, id)
	}
	return nil
}
