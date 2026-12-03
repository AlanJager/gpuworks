package store

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// A batch deletion at its limit holds the store's single writer for one
// transaction (docs/dev/batch-operations.md, Scale): 200 models, each with
// file rows on a node and a stopped deployment that goes with it, are deleted
// while heartbeats keep writing. The deletion's transaction stays within the
// 100 ms target, and no heartbeat waits longer than the target and a half.
//
// The batch runs three times, on three sets of 200 models, and the fastest
// round is held to the target: a shared, loaded machine stretches single
// rounds by its own scheduling, while the statements the transaction runs
// are the same each time. Every round is logged. The race detector slows
// each statement by an amount that has nothing to do with the code, so under
// it the rounds are logged and not judged.
//
//	go test ./internal/server/store/ -run TestDeleteModelsAtTheLimitHoldsTheWriterBriefly -count=1 -v
func TestDeleteModelsAtTheLimitHoldsTheWriterBriefly(t *testing.T) {
	const (
		items  = 200
		rounds = 3
		nodes  = 8
		target = 100 * time.Millisecond
	)
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	for i := range nodes {
		if _, err := s.RegisterNode(fmt.Sprintf("hb-%d", i), HashToken("t"), fmt.Sprintf("hb-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	batches := make([][]uint, rounds)
	for r := range rounds {
		for i := range items {
			name := fmt.Sprintf("scale-%d-%d", r, i)
			m, err := s.UpsertModel(&Model{Source: "huggingface", SourceID: "org/" + name, Revision: "main", Name: name})
			if err != nil {
				t.Fatal(err)
			}
			for n := range 2 {
				if err := s.DB().Create(&ModelFile{ModelID: m.ID, NodeID: uint(n + 1), StorageID: 1, Path: fmt.Sprintf("/m/%s/%d", name, n), State: proto.MFPresent}).Error; err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.CreateDeployment(&Deployment{Name: "stopped-" + name, ServedName: "stopped-" + name, ModelID: m.ID, State: DeployStopped}); err != nil {
				t.Fatal(err)
			}
			batches[r] = append(batches[r], m.ID)
		}
	}

	type round struct {
		held, slowest time.Duration
		heartbeats    int
	}
	results := make([]round, rounds)
	for r, ids := range batches {
		// Heartbeats as the fleet sends them, batched per tick, from before
		// the batch starts until after it is done.
		stop := make(chan struct{})
		var wg sync.WaitGroup
		var mu sync.Mutex
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				seen := make(map[string]time.Time, nodes)
				for i := range nodes {
					seen[fmt.Sprintf("hb-%d", i)] = time.Now().UTC()
				}
				began := time.Now()
				if err := s.TouchNodesAt(seen); err != nil {
					t.Error(err)
					return
				}
				took := time.Since(began)
				mu.Lock()
				results[r].heartbeats++
				results[r].slowest = max(results[r].slowest, took)
				mu.Unlock()
				time.Sleep(time.Millisecond)
			}
		}()
		time.Sleep(20 * time.Millisecond)

		began := time.Now()
		out, err := s.DeleteModels(ids, true)
		held := time.Since(began)
		time.Sleep(20 * time.Millisecond)
		close(stop)
		wg.Wait()
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range out {
			if o.Err != nil || len(o.Deployments) != 1 {
				t.Fatalf("model %d: err=%v deployments=%d", o.ID, o.Err, len(o.Deployments))
			}
		}
		var left int64
		if err := s.DB().Model(&Model{}).Where("id IN ?", ids).Count(&left).Error; err != nil || left != 0 {
			t.Fatalf("%d models left (%v)", left, err)
		}
		results[r].held = held
		t.Logf("round %d: deleted %d models with their files and stopped deployments in %v; %d heartbeat writes alongside, slowest %v (race=%v)",
			r+1, items, held, results[r].heartbeats, results[r].slowest, raceDetectorEnabled)
		if results[r].heartbeats == 0 {
			t.Fatalf("round %d: no heartbeat was written alongside the batch", r+1)
		}
	}
	if raceDetectorEnabled {
		return
	}
	best := slices.MinFunc(results, func(a, b round) int { return int(a.held - b.held) })
	if best.held > target {
		t.Errorf("the fastest round held the writer %v, over the %v target", best.held, target)
	}
	if best.slowest > target+target/2 {
		t.Errorf("in the fastest round a heartbeat waited %v, over %v", best.slowest, target+target/2)
	}
}

// The write lock's hold time is what the scale test measures, and a loaded
// machine stretches it; what makes it short is that the batch runs the same
// statements however many models it deletes. Deleting 20 models and deleting
// 200, each with file rows and a stopped deployment, runs the same number of
// statements.
//
//	go test ./internal/server/store/ -run TestDeleteModelsRunsAsManyStatementsForAnyBatchSize -count=1 -v
func TestDeleteModelsRunsAsManyStatementsForAnyBatchSize(t *testing.T) {
	s := newTestStore(t)
	t.Cleanup(func() { _ = s.Close() })
	seed := func(prefix string, n int) []uint {
		ids := make([]uint, 0, n)
		for i := range n {
			name := fmt.Sprintf("%s-%d", prefix, i)
			m, err := s.UpsertModel(&Model{Source: "huggingface", SourceID: "org/" + name, Revision: "main", Name: name})
			if err != nil {
				t.Fatal(err)
			}
			for node := range 2 {
				if err := s.DB().Create(&ModelFile{ModelID: m.ID, NodeID: uint(node + 1), StorageID: 1, Path: fmt.Sprintf("/m/%s/%d", name, node), State: proto.MFPresent}).Error; err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.CreateDeployment(&Deployment{Name: "stopped-" + name, ServedName: "stopped-" + name, ModelID: m.ID, State: DeployStopped}); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, m.ID)
		}
		return ids
	}
	small, large := seed("small", 20), seed("large", 200)
	var statements atomic.Int64
	count := func(*gorm.DB) { statements.Add(1) }
	cb := s.DB().Callback()
	const hook = "test:count_statements"
	for _, register := range []func() error{
		func() error { return cb.Query().After("gorm:query").Register(hook, count) },
		func() error { return cb.Create().After("gorm:create").Register(hook, count) },
		func() error { return cb.Update().After("gorm:update").Register(hook, count) },
		func() error { return cb.Delete().After("gorm:delete").Register(hook, count) },
		func() error { return cb.Row().After("gorm:row").Register(hook, count) },
		func() error { return cb.Raw().After("gorm:raw").Register(hook, count) },
	} {
		if err := register(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = cb.Query().Remove(hook)
		_ = cb.Create().Remove(hook)
		_ = cb.Update().Remove(hook)
		_ = cb.Delete().Remove(hook)
		_ = cb.Row().Remove(hook)
		_ = cb.Raw().Remove(hook)
	})
	run := func(ids []uint) int64 {
		t.Helper()
		statements.Store(0)
		out, err := s.DeleteModels(ids, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range out {
			if o.Err != nil {
				t.Fatalf("model %d: %v", o.ID, o.Err)
			}
		}
		return statements.Load()
	}
	few, many := run(small), run(large)
	t.Logf("20 models: %d statements; 200 models: %d statements", few, many)
	if few != many {
		t.Fatalf("deleting 200 models ran %d statements and deleting 20 ran %d: some statement runs per model", many, few)
	}
}
