//go:build linux

package modelscan

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestMetadataAccessFailureSurvivesRealPermissionDenial(t *testing.T) {
	if path := os.Getenv("GPUWORKS_TEST_METADATA_ACCESS_PATH"); path != "" {
		report, err := ParseMetadata(context.Background(), path)
		result := map[string]string{"failure": report.AccessFailure}
		if err != nil {
			result["error"] = err.Error()
		}
		_ = json.NewEncoder(os.Stdout).Encode(result)
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "gpuworks-metadata-access-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	model := filepath.Join(dir, "model")
	if err := os.Mkdir(model, 0755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"config.json": `{"model_type":"qwen3"}`, "model.safetensors": "weights"} {
		if err := os.WriteFile(filepath.Join(model, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(model, "config.json"), 0000); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		report, err := ParseMetadata(context.Background(), model)
		if err != nil || !strings.Contains(report.AccessFailure, "permission denied") {
			t.Fatalf("report=%+v err=%v", report, err)
		}
		return
	}
	// CI may run as root. Exercise the same real filesystem reader as an
	// unprivileged child rather than skipping the permission regression.
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	copyPath := filepath.Join(dir, "reader.test")
	out, err := os.OpenFile(copyPath, os.O_CREATE|os.O_WRONLY, 0755)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		t.Fatalf("copy: %v %v", copyErr, closeErr)
	}
	command := exec.Command(copyPath, "-test.run=^TestMetadataAccessFailureSurvivesRealPermissionDenial$")
	command.Env = append(os.Environ(), "GPUWORKS_TEST_METADATA_ACCESS_PATH="+model)
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	raw, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v %s", err, raw)
	}
	var result map[string]string
	if err := json.Unmarshal(raw, &result); err != nil || result["error"] != "" || !strings.Contains(result["failure"], "permission denied") {
		t.Fatalf("child result: %s %v", raw, err)
	}
}

func TestMetadataWithinRetainsAncestorAccessFailure(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	write(t, filepath.Join(outside, "config.json"), `{"model_type":"qwen3"}`)
	write(t, filepath.Join(root, "parent/child/config.json"), `{"model_type":"qwen3"}`)
	write(t, filepath.Join(root, "parent/child/model.safetensors"), "weights")
	if err := os.Symlink(filepath.Join(outside, "config.json"), filepath.Join(root, "parent/config.json")); err != nil {
		t.Fatal(err)
	}
	report, err := ParseMetadataWithin(context.Background(), root, filepath.Join(root, "parent/child"))
	if err != nil || report.AccessFailure == "" {
		t.Fatalf("ancestor failure lost: %+v %v", report, err)
	}
}
