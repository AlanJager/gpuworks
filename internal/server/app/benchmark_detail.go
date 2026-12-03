package app

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/store"
	benchmeta "gpuworks.ai/gpuworks/pkg/bench"
)

// agentBenchmarkDetailSink stages the per-request detail chunks of
// agent-origin runs and publishes a point's detail only as a whole stream, or
// as the usable prefix of one with a gap, marked truncated (ADR 0117).
//
// Every chunk but the final one is proto.BenchmarkDetailChunkSize bytes, so a
// staging file of length s × chunk size holds exactly chunks 0..s-1. Chunk s
// is written only at that length; any other chunk is a gap, and every later
// one then mismatches as well. Contiguity is read from the file, not from
// memory: it holds across restarts and needs no other record.
type agentBenchmarkDetailSink struct {
	root  string
	store *store.Store
	log   *slog.Logger
	mu    sync.Mutex
}

// newAgentBenchmarkDetailSink settles what earlier processes or generations
// staged: a finished agent-origin run's staging can receive nothing more.
func newAgentBenchmarkDetailSink(root string, st *store.Store, log *slog.Logger) *agentBenchmarkDetailSink {
	if log == nil {
		log = slog.Default()
	}
	d := &agentBenchmarkDetailSink{root: root, store: st, log: log}
	d.settleStaged("", true)
	return d
}

// benchmarkDetailLimits are the run's bound on staged compressed bytes (the
// bound the sink has always applied) and on decompressed bytes when a stream
// is validated or salvaged.
func benchmarkDetailLimits(run *store.BenchmarkRun) (staged, raw int64) {
	capMB := run.DetailCapMB
	if capMB <= 0 {
		capMB = benchmeta.DefaultDetailCapMB
	}
	capMB = min(capMB, benchmeta.MaxDetailCapMB)
	raw = int64(capMB) * 1024 * 1024
	return raw - 4096, raw
}

func benchmarkRunEnded(state string) bool {
	return state == "done" || state == "failed" || state == "canceled"
}

func stagedSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// Handle stages one chunk and, on the final one, settles the point.
func (d *agentBenchmarkDetailSink) Handle(nodeUUID string, st proto.BenchmarkStatus) {
	if d == nil || st.ID == 0 || st.PointIndex <= 0 || st.DetailSeq < 0 {
		return
	}
	run, err := d.store.GetBenchmarkRun(st.ID)
	if err != nil || !run.KeepDetail || run.LoadOrigin != nodeUUID {
		return
	}
	if err := os.MkdirAll(d.root, 0755); err != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	staged := api.BenchmarkDetailStagingPath(d.root, st.ID, st.PointIndex)
	if st.DetailSeq == 0 {
		_ = os.Remove(staged)
	}
	limit, _ := benchmarkDetailLimits(run)
	size := stagedSize(staged)
	whole := size == int64(st.DetailSeq)*proto.BenchmarkDetailChunkSize &&
		(st.DetailFinal || len(st.DetailChunk) == proto.BenchmarkDetailChunkSize) &&
		size+int64(len(st.DetailChunk)) <= limit
	if whole && len(st.DetailChunk) > 0 {
		whole = appendChunk(staged, st.DetailChunk) == nil
	}
	if st.DetailFinal {
		d.settleLocked(run, st.PointIndex, whole)
	}
}

func appendChunk(path string, chunk []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(chunk)
	return errors.Join(err, f.Close())
}

// NodeLeft settles the node's staged points once its session ended because
// this member stopped leading (ADR 0117 decision 5): their remaining chunks
// go to another member.
func (d *agentBenchmarkDetailSink) NodeLeft(nodeUUID string) {
	if d != nil && nodeUUID != "" {
		d.settleStaged(nodeUUID, false)
	}
}

// settleStaged walks the staging files. With node set it settles that node's
// points; otherwise it removes what no longer belongs to a point and settles
// finished agent-origin runs, leaving the staging of runs still in progress
// (ADR 0117 decision 6). sweep also removes crashed writers' temporaries.
func (d *agentBenchmarkDetailSink) settleStaged(node string, sweep bool) {
	entries, err := os.ReadDir(d.root)
	if err != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, entry := range entries {
		runID, seq, staged, temporary := api.ParseBenchmarkDetailStaging(entry.Name())
		path := filepath.Join(d.root, entry.Name())
		if !entry.Type().IsRegular() || (temporary && !sweep) || (!staged && !temporary) {
			continue
		}
		if temporary {
			_ = os.Remove(path)
			continue
		}
		run, err := d.store.GetBenchmarkRun(runID)
		if errors.Is(err, store.ErrNotFound) {
			_ = os.Remove(path)
			continue
		}
		if err != nil || (node != "" && run.LoadOrigin != node) {
			continue
		}
		if sweep {
			if point, err := d.store.GetBenchmarkPoint(runID, seq); err == nil && point.DetailPath != "" {
				_ = os.Remove(path)
				continue
			}
			if run.LoadOrigin == "server" || !benchmarkRunEnded(run.State) {
				continue // its writer or its chunks may still come
			}
		}
		d.settleLocked(run, seq, false)
	}
}

// settleLocked publishes point seq's staged detail: as it is when it is a
// whole valid gzip stream, otherwise its usable prefix marked truncated, or
// nothing. whole reports that every chunk up to the final one arrived in
// order. A gap the run's cap explains is a truncation; any other gap, and a
// contiguous stream that fails verification, gets
// BENCHMARK_DETAIL_PARTS_MISSING, also when no prefix is usable. A point that
// already references detail keeps it. The staging file is removed only once
// what it settles is committed, so a failed write is settled again when the
// next sink is assembled.
func (d *agentBenchmarkDetailSink) settleLocked(run *store.BenchmarkRun, seq int, whole bool) {
	staged := api.BenchmarkDetailStagingPath(d.root, run.ID, seq)
	limit, raw := benchmarkDetailLimits(run)
	if api.BenchmarkDetailValid(staged, raw) {
		if d.publish(run.ID, seq, staged) {
			_ = os.Remove(staged)
		}
		return
	}
	if point, err := d.store.GetBenchmarkPoint(run.ID, seq); err == nil && point.DetailPath != "" {
		_ = os.Remove(staged)
		return
	}
	capped := !whole && stagedSize(staged)+proto.BenchmarkDetailChunkSize > limit
	if !capped {
		if err := d.store.AddBenchmarkWarning(run.ID, proto.BenchmarkWarningDetailPartsMissing); err != nil {
			d.log.Warn("benchmark detail warning was not recorded", "run", run.ID, "point", seq, "err", err)
			return
		}
	}
	salvaged, records, err := api.SalvageBenchmarkDetail(staged, raw)
	if err != nil {
		d.log.Warn("benchmark detail prefix was not salvaged", "run", run.ID, "point", seq, "err", err)
		return
	}
	if salvaged != "" {
		published := d.publish(run.ID, seq, salvaged)
		_ = os.Remove(salvaged)
		if !published {
			return
		}
	}
	_ = os.Remove(staged)
	d.log.Info("benchmark detail incomplete", "run", run.ID, "point", seq, "retained_records", records, "capped", capped)
}

// publish publishes file as the point's detail and commits the reference,
// reporting whether both succeeded. The caller still owns file.
func (d *agentBenchmarkDetailSink) publish(runID uint, seq int, file string) bool {
	path, err := api.PublishBenchmarkDetail(d.root, runID, seq, file)
	if err == nil {
		err = d.store.SetBenchmarkPointDetail(runID, seq, path)
	}
	if err != nil {
		d.log.Warn("benchmark detail was not published", "run", runID, "point", seq, "err", err)
		return false
	}
	return true
}
