package modeldownload

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/testenv"
)

func TestForceRegistrationThroughRealAgent(t *testing.T) {
	env := testenv.New(t)
	node := env.AddNode("forced-registration", testenv.WithDriverName("fake"))
	env.WaitNodeOnline(t, node.Name)
	api := env.API(t)
	post := func(path string, force bool, status int) map[string]any {
		t.Helper()
		request := map[string]any{"node_uuid": node.UUID, "path": path}
		if force {
			request["force"] = true
		}
		body, _ := json.Marshal(request)
		response, err := api.PostJSON("/api/v1/models/local", body)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		raw, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != status {
			t.Fatalf("force=%v status=%d want=%d body=%s err=%v", force, response.StatusCode, status, raw, err)
		}
		var result map[string]any
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	for name, files := range map[string]map[string]string{
		"empty": {}, "partial": {"model.part": "partial"},
		"broken-config": {"config.json": "{", "model.safetensors": "weights"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), name)
			if err := os.Mkdir(dir, 0755); err != nil {
				t.Fatal(err)
			}
			for name, content := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			post(dir, false, http.StatusBadRequest)
			result := post(dir, true, http.StatusCreated)
			if result["registration_warning"] == nil || result["registration_warning"] == "" {
				t.Fatalf("missing warning: %v", result)
			}
			id := result["id"].(float64)
			response, err := api.Get(fmt.Sprintf("/api/v1/models/%.0f", id))
			if err != nil {
				t.Fatal(err)
			}
			var detail struct {
				Nodes []struct {
					Path      string `json:"path"`
					State     string `json:"state"`
					SizeBytes int64  `json:"size_bytes"`
				} `json:"nodes"`
			}
			err = json.NewDecoder(response.Body).Decode(&detail)
			response.Body.Close()
			// The unchanged Agent stops at failed recognition, before measuring
			// bytes. Registration keeps the existing unknown-size value.
			if err != nil || len(detail.Nodes) != 1 || detail.Nodes[0].Path != dir || detail.Nodes[0].State != "registered" || detail.Nodes[0].SizeBytes != 0 {
				t.Fatalf("detail=%+v err=%v", detail, err)
			}
			if again := post(dir, true, http.StatusCreated); again["id"] != id {
				t.Fatal("duplicate model")
			}
			for name, content := range files {
				got, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil || string(got) != content {
					t.Fatalf("changed %s", name)
				}
			}
		})
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "config.json"), []byte(`{"model_type":"qwen3"}`), 0600); err != nil {
		t.Fatal(err)
	}
	model := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "config.json"), filepath.Join(model, "config.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(model, "model.safetensors"), []byte("weights"), 0600); err != nil {
		t.Fatal(err)
	}
	post(model, false, http.StatusBadRequest)
	result := post(model, true, http.StatusCreated)
	if !strings.Contains(fmt.Sprint(result["registration_warning"]), "config.json") {
		t.Fatalf("existing diagnostic lost: %v", result)
	}
	post(filepath.Join(model, "missing"), true, http.StatusBadRequest)
}
