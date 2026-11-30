package controller

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// refusingInferenceNodeHandler refuses every reservation, as a cloud platform
// does whose GPU leases no longer match; it counts the attempts and records
// what it was asked to compensate.
type refusingInferenceNodeHandler struct {
	recordingInferenceNodeHandler
	err      error
	attempts int
}

func (h *refusingInferenceNodeHandler) BeforeCreate(context.Context, provider.InferenceNodeCreateRequest) error {
	h.attempts++
	return h.err
}

// A replica whose node's platform refuses to reserve the resources behind
// its cards starts nothing and says so on the deployment's timeline - the
// node and the cards, not the provider's text - instead of failing the pass
// into the log with no event (GWKS-507). The deployment is then left out of
// node status batches for the pool backoff, and a pass within the window
// writes no second record, so a platform that keeps refusing is not asked on
// every batch.
func TestARefusedExternalReservationIsRecordedAndBackedOff(t *testing.T) {
	st, hub, nodes, model := poolFixture(t, "reservation_refused", 1, 2)
	dep := poolDeployment(t, st, model, nodes[0].ID, 1, store.PlacementSpread, map[string][]string{"gpuworks.ai/node": {nodes[0].UUID}})
	handler := &refusingInferenceNodeHandler{err: errors.New("Cloud GPU gpu-1 no longer matches its resource leases")}
	c := New(st, hub, nil)
	c.SetInferenceNodeLifecycleHandler(handler)
	now := time.Now()
	c.now = func() time.Time { return now }
	if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
		t.Fatalf("a refused reservation failed the pass: %v", err)
	}
	if insts, _ := st.InstancesForDeployment(dep.ID); len(insts) != 0 {
		t.Fatalf("instances written for a refused reservation: %+v", insts)
	}
	events := eventCodes(t, st, dep.ID, store.EventDeploymentUnschedulable)
	want := []map[string]any{{"scheduler": map[string]any{"code": "external_resource_unavailable", "params": map[string]any{
		"node": nodes[0].DisplayName(), "gpus": []any{float64(0)},
	}}}}
	if !reflect.DeepEqual(events, want) {
		got, _ := json.Marshal(events)
		t.Fatalf("events = %s", got)
	}
	if !c.pool.waitingRecently(dep.ID, now) {
		t.Fatal("the deployment is not backed off from node status batches")
	}
	if handler.attempts != 1 {
		t.Fatalf("reservation attempts = %d", handler.attempts)
	}
	if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
		t.Fatal(err)
	}
	if again := eventCodes(t, st, dep.ID, store.EventDeploymentUnschedulable); len(again) != 1 {
		t.Fatalf("a repeat within the window was written again: %v", again)
	}
	// Once the platform reserves, the replica starts.
	handler.err = nil
	if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
		t.Fatal(err)
	}
	if got := replicaNodes(t, st, dep.ID); got[nodes[0].ID] != 1 {
		t.Fatalf("replicas = %v after the platform reserved", got)
	}
}

// A reservation cancelled with the pass is not a refusal: the pass fails and
// nothing is recorded.
func TestACancelledReservationIsNotRecorded(t *testing.T) {
	st, hub, nodes, model := poolFixture(t, "reservation_cancelled", 1, 1)
	dep := poolDeployment(t, st, model, nodes[0].ID, 1, store.PlacementSpread, map[string][]string{"gpuworks.ai/node": {nodes[0].UUID}})
	ctx, cancel := context.WithCancel(context.Background())
	c := New(st, hub, nil)
	c.SetInferenceNodeLifecycleHandler(&cancellingInferenceNodeHandler{cancel: cancel})
	if err := c.reconcileDeployment(ctx, dep.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the cancellation", err)
	}
	if events := eventCodes(t, st, dep.ID, store.EventDeploymentUnschedulable); len(events) != 0 {
		t.Fatalf("a cancelled pass recorded %v", events)
	}
}

type cancellingInferenceNodeHandler struct {
	recordingInferenceNodeHandler
	cancel context.CancelFunc
}

func (h *cancellingInferenceNodeHandler) BeforeCreate(ctx context.Context, _ provider.InferenceNodeCreateRequest) error {
	h.cancel()
	return ctx.Err()
}
