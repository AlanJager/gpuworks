package lifecycle_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// Scaling records desired state, even while a pinned card is occupied by
// another deployment. A free card outside that selection must neither be
// claimed as room nor used for the extra replica; the controller must name
// who holds the pinned card. Growing past what the pinned cards hold at once
// is refused at once with the figures (GWKS-572), and the desired count is
// left as it was.
func TestPinnedReplicaScaleReportsBusyAndPreservesDesiredCount(t *testing.T) {
	env := testenv.New(t)
	env.AddNode("pinned-replica", testenv.WithGPUs(3, testenv.GPUSpec{Model: "A100", VRAMMB: 24576}), testenv.WithDriverName("docker"))
	env.WaitNodeOnline(t, "pinned-replica")
	nodes, err := env.Store().ListNodes()
	if err != nil || len(nodes) != 1 {
		t.Fatalf("nodes=%v err=%v", nodes, err)
	}
	model, err := env.Store().UpsertModel(&store.Model{Source: "huggingface", SourceID: "pinned-model", Revision: "main", Name: "pinned-model", Arch: "Qwen3ForCausalLM", WeightBytes: 1 << 30, Meta: `{"model_type":"qwen3","num_hidden_layers":1,"hidden_size":256,"num_attention_heads":8,"num_key_value_heads":8,"max_position_embeddings":2048}`})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Store().UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: nodes[0].ID, State: proto.MFPresent, Path: testenv.ModelDir(t, "pinned")}); err != nil {
		t.Fatal(err)
	}
	api := env.API(t)
	create := func(name, gpus string) dto.Deployment {
		t.Helper()
		body := fmt.Sprintf(`{"name":%q,"served_name":%q,"model_id":%d,"node_uuid":%q,"placement_mode":"manual","placement":{"tp":1,"gpus":%s},"replicas":1,"quick_params":{"max_model_len":256}}`, name, name, model.ID, nodes[0].UUID, gpus)
		resp, err := api.PostJSON("/api/v1/deployments", []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %s=%d %s", name, resp.StatusCode, data)
		}
		var dep dto.Deployment
		if err := json.Unmarshal(data, &dep); err != nil {
			t.Fatal(err)
		}
		waitRunning(t, env, dep.ID)
		return dep
	}
	// The holder takes card 1 first; the pinned deployment then starts on
	// card 0, the one of its two cards left.
	create("card-one-holder", `[1]`)
	dep := create("pinned-pair", `[0,1]`)
	path := fmt.Sprintf("/api/v1/deployments/%d", dep.ID)
	scale := func(replicas int) (int, string) {
		resp, err := api.Do(mustRequest(t, http.MethodPut, env.URL()+path+"/replicas", fmt.Sprintf(`{"replicas":%d}`, replicas)))
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(data)
	}
	if status, data := scale(2); status != http.StatusOK {
		t.Fatalf("scale=%d %s", status, data)
	}
	env.Eventually(t, 10*time.Second, func() bool {
		resp, err := api.Get(path)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		var current dto.Deployment
		return json.NewDecoder(resp.Body).Decode(&current) == nil && current.Replicas == 2 && current.PlacementStatus != nil && current.PlacementStatus.Unscheduled == 1 && current.PlacementStatus.Reason != nil && current.PlacementStatus.Reason.Code == "pinned_gpus_unavailable"
	})
	resp, err := api.Get(path + "/candidates")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var candidates dto.DeploymentCandidates
	if err := json.NewDecoder(resp.Body).Decode(&candidates); err != nil {
		t.Fatal(err)
	}
	if candidates.Counts["room"] != 0 || candidates.Counts["busy"] != 1 || len(candidates.Items) != 1 || candidates.Items[0].FreeGPUs != 0 {
		t.Fatalf("pinned pool claims unused card as room: %+v", candidates)
	}
	rows, err := env.Store().InstancesForDeployment(dep.ID)
	if err != nil || len(rows) != 1 || rows[0].GPUIndexes != "[0]" {
		t.Fatalf("pinned replica moved or overcommitted: %+v %v", rows, err)
	}
	event, found, err := env.Store().LatestScheduleEvent(dep.ID)
	if err != nil || !found || event.Code != store.EventDeploymentUnschedulable ||
		!strings.Contains(event.Data, `"gpus":"0, 1"`) || !strings.Contains(event.Data, `"holders":[{"deployment":"card-one-holder","state":"running"}]`) {
		t.Fatalf("missing refusal event: %+v found=%v err=%v", event, found, err)
	}
	status, data := scale(3)
	if status != http.StatusBadRequest || !strings.Contains(data, `"code":"PINNED_GPUS_TOO_FEW"`) || !strings.Contains(data, `"maximum":2`) {
		t.Fatalf("scale past the pinned cards=%d %s", status, data)
	}
	if row, err := env.Store().GetDeployment(dep.ID); err != nil || row.Replicas != 2 {
		t.Fatalf("a refused scale changed the desired count: %+v %v", row, err)
	}
}
