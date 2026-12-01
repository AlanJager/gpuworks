package extmodule

import (
	"context"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// A held node's work can go from none back to some without new scheduling:
// a replica whose engine exits there leaves the node with no active
// instance until the controller recovers it in place, and the recovery then
// gives it one again, while the node stays held. A holder hears both changes
// as store.NodeWorkChanged and reads 0 and then 1 from NodeFleetWork, so a
// holder that keeps a capacity must not hand a held node's share elsewhere
// only because its work read 0 (docs/dev/extensions.md, the holders and
// the node fleet).
// The retry backoff is long enough for the watch to read the node idle
// between the crash and the recovery. On a real server with a fake agent.
//
//	go test ./internal/testenv/extmodule -run TestAHeldNodeGetsItsWorkBackByRecoveryInPlace -v
func TestAHeldNodeGetsItsWorkBackByRecoveryInPlace(t *testing.T) {
	holder := &fakeHolder{}
	mod := &fakeModule{name: "fake", holder: holder}
	e := testenv.NewWithExtensions(t, app.Extensions{Modules: []app.Module{mod}}, nil)
	e.SetControllerRetryPolicy(20*time.Second, 3)
	agent := e.AddNode("recover-work", testenv.WithGPUs(2, testenv.GPUSpec{Model: "A100", VRAMMB: 24576}), testenv.WithDriverName("docker"))
	e.WaitNodeOnline(t, "recover-work")
	e.WaitNodeGPUs(t, "recover-work", 2)
	nodes, err := e.Store().ListNodes()
	if err != nil || len(nodes) != 1 {
		t.Fatalf("nodes = %+v, %v", nodes, err)
	}
	home := nodes[0]
	model, err := e.Store().UpsertModel(&store.Model{Source: "huggingface", SourceID: "zstackai/qwen3-4b-fake", Revision: "main", Name: "qwen3-4b-fake", Arch: "Qwen3ForCausalLM", WeightBytes: 1 << 30,
		Meta: `{"model_type":"qwen3","architectures":["Qwen3ForCausalLM"],"num_hidden_layers":1,"hidden_size":256,"num_attention_heads":8,"num_key_value_heads":8,"max_position_embeddings":2048}`})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store().UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: home.ID, State: proto.MFPresent, Path: testenv.ModelDir(t, "recover-work")}); err != nil {
		t.Fatal(err)
	}

	sub := mod.host.Bus().Subscribe(64, store.NodeFleetTopic)
	defer sub.Close()
	workOf := func() int {
		t.Helper()
		fleet, err := mod.host.NodeFleetWork(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range fleet {
			if w.ID == home.ID {
				return w.ActiveInstances
			}
		}
		t.Fatalf("node %d not in the fleet %+v", home.ID, fleet)
		return 0
	}
	announced := func(what string) {
		t.Helper()
		deadline := time.After(15 * time.Second)
		for {
			select {
			case ev := <-sub.C():
				if c, ok := store.NodeFleetChangeOf(ev); ok && c == (store.NodeFleetChange{NodeID: home.ID, Kind: store.NodeWorkChanged}) {
					return
				}
			case <-deadline:
				t.Fatalf("no work event for %s", what)
			}
		}
	}
	held := func(what string) {
		t.Helper()
		if s, by := schedulingOf(t, e, home.UUID); s != store.NodeCordoned || by != "fakehold" {
			t.Fatalf("%s: node scheduling = %s by %q, want held", what, s, by)
		}
	}
	if got := workOf(); got != 0 {
		t.Fatalf("work before any deployment = %d", got)
	}

	pinned := deployOn(t, e, model, "pinned-work", map[string]any{"node_uuid": home.UUID, "placement_mode": "manual"})
	first := runningOf(t, e, pinned, "")
	announced("the first replica")
	holder.on.Store(true)
	mod.host.ReapplySchedulingHolds()
	e.Eventually(t, 5*time.Second, func() bool {
		s, by := schedulingOf(t, e, home.UUID)
		return s == store.NodeCordoned && by == "fakehold"
	})
	if got := workOf(); got != 1 {
		t.Fatalf("work of the held node running its replica = %d, want 1", got)
	}

	agent.Driver.Exit("gpuworks-"+first.UUID[:12], 1)
	announced("the crash")
	if got := workOf(); got != 0 {
		t.Fatalf("work of the held node after the crash = %d, want 0", got)
	}
	held("after the crash")

	again := runningOf(t, e, pinned, first.UUID)
	if again.NodeID != home.ID {
		t.Fatalf("the replica was recovered on node %d, want its own %d", again.NodeID, home.ID)
	}
	announced("the recovery")
	if got := workOf(); got != 1 {
		t.Fatalf("work of the held node after the recovery = %d, want 1", got)
	}
	held("after the recovery")
}
