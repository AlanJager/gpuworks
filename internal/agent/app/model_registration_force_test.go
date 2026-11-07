package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

func forcedRegistrationResult(t *testing.T, n *NodeRuntime, ctx context.Context, path string, storageID uint) (registerPathResult, proto.ModelRegistrationCheck) {
	t.Helper()
	result, err := n.OnRPC(ctx, proto.RPCRegisterPath, mustRaw(t, map[string]any{"path": path, "storage_id": storageID, "inspect_metadata": true, "force": true}))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		registerPathResult
		Check proto.ModelRegistrationCheck `json:"check"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	return got.registerPathResult, got.Check
}

func TestForceRegistrationStillChecksModelContent(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"empty":         {},
		"unknown":       {"custom.weights": "weights"},
		"broken":        {"config.json": "{", "model.safetensors": "weights"},
		"missing shard": {"config.json": `{"model_type":"qwen3"}`, "model.safetensors.index.json": `{"weight_map":{"x":"absent.safetensors"}}`},
		"unfinished":    {"model.part": "partial", "model.part.state": "state"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			var size int64
			for name, content := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
				size += int64(len(content))
			}
			n := &NodeRuntime{}
			result, check := forcedRegistrationResult(t, n, context.Background(), dir, 0)
			if check.Failure != "" || check.Warning == "" || result.Metadata == nil || result.SizeBytes != size || result.Path != dir {
				t.Fatalf("result=%+v check=%+v", result, check)
			}
			if err := result.Metadata.ValidateSingleEntry(); err == nil {
				t.Fatal("recognition was made successful by force")
			}
			if _, err := n.OnRPC(context.Background(), proto.RPCRegisterPath, mustRaw(t, map[string]any{"path": dir})); err == nil {
				t.Fatal("normal registration no longer rejects")
			}
			for name, content := range files {
				actual, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil || string(actual) != content {
					t.Fatalf("file changed: %s", name)
				}
			}
		})
	}
}

func TestForceRegistrationRetainsValidMetadata(t *testing.T) {
	dir := t.TempDir()
	writeModel(t, dir, "weights")
	result, check := forcedRegistrationResult(t, &NodeRuntime{}, context.Background(), dir, 0)
	if check.Failure != "" || result.Metadata == nil || result.Metadata.ConfigRaw == "" || result.Metadata.ValidateSingleEntry() != nil || result.SizeBytes == 0 {
		t.Fatalf("result=%+v check=%+v", result, check)
	}
}

func TestForceRegistrationRetainsNonBlockingDiagnostic(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{"config.json": `{"model_type":"qwen3"}`, "model.safetensors": "weights"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	result, check := forcedRegistrationResult(t, &NodeRuntime{}, context.Background(), dir, 0)
	if result.Metadata == nil || result.Metadata.ValidateSingleEntry() != nil || check.Failure != "" || !strings.Contains(check.Warning, "unknown task") {
		t.Fatalf("result=%+v check=%+v", result, check)
	}
}

func TestForceRegistrationRejectsFilesystemAndScopeFailures(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", filepath.Join(dir, "missing"), file} {
		_, check := forcedRegistrationResult(t, &NodeRuntime{}, context.Background(), path, 0)
		if check.Failure == "" {
			t.Fatalf("accepted %q", path)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, check := forcedRegistrationResult(t, &NodeRuntime{}, ctx, dir, 0)
	if !strings.Contains(check.Failure, "canceled") {
		t.Fatalf("cancellation=%+v", check)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "config.json"), []byte(`{"model_type":"qwen3"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"config.json", "README.md"} {
		t.Run(name, func(t *testing.T) {
			model := t.TempDir()
			writeModel(t, model, "weights")
			if err := os.RemoveAll(filepath.Join(model, name)); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(outside, "config.json"), filepath.Join(model, name)); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(model, "unfinished.part"), []byte("part"), 0600); err != nil {
				t.Fatal(err)
			}
			_, got := forcedRegistrationResult(t, &NodeRuntime{}, context.Background(), model, 0)
			if got.Failure == "" || !strings.Contains(got.Failure, name) {
				t.Fatalf("escape ignored: %+v", got)
			}
		})
	}
	r := newStorageTestRuntime(t)
	r.applyStorages([]proto.StorageTask{{ID: 2, Name: "models", Type: proto.StorageSharedDir, Path: dir}})
	<-r.storage.trigger
	r.checkStorages(context.Background(), true)
	_, check = forcedRegistrationResult(t, r.NodeRuntime, context.Background(), outside, 2)
	if check.Failure != modelmetadata.ErrOutsideScope.Error() {
		t.Fatalf("storage escape=%+v", check)
	}
}
