//go:build docker

package l3

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestFakeEngineShellImage pins the two images test/fake-engine/Dockerfile
// builds: the default (a plain build, and --target engine as
// `make fake-engine-image` builds it) is the scratch engine with no shell, and
// --target shell (`make fake-engine-shell-image`) is the same engine on busybox,
// with a shell that `docker exec` can run in a live engine container.
//
//	make fake-engine && CGO_ENABLED=0 go test -tags=docker -run '^TestFakeEngineShellImage$' -v ./test/l3/
func TestFakeEngineShellImage(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		skipDocker(t, err)
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		skipDocker(t, fmt.Errorf("docker daemon unavailable: %w", err))
	}
	_, file, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "../.."))
	dir := filepath.Join(root, "test", "fake-engine")
	if _, err := os.Stat(filepath.Join(dir, "aliases.tar")); err != nil {
		err = fmt.Errorf("test/fake-engine/aliases.tar is absent (make fake-engine): %w", err)
		if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	suffix := fmt.Sprint(time.Now().UnixNano())
	plain, engine, shell := "gpuworks/fake-engine:l3-plain-"+suffix, "gpuworks/fake-engine:l3-engine-"+suffix, "gpuworks/fake-engine:l3-sh-"+suffix
	t.Cleanup(func() { _ = exec.Command("docker", "image", "rm", "-f", plain, engine, shell).Run() })
	build := func(tag, target string) {
		t.Helper()
		args := []string{"build", "--pull=false", "-t", tag}
		if target != "" {
			args = append(args, "--target", target)
		}
		if base := os.Getenv("GPUWORKS_L3_SHELL_BASE_IMAGE"); base != "" {
			args = append(args, "--build-arg", "GPUWORKS_L3_SHELL_BASE_IMAGE="+base)
		}
		if out, err := exec.Command("docker", append(args, dir)...).CombinedOutput(); err != nil {
			t.Fatalf("docker build %s (target %q): %v: %s", tag, target, err, out)
		}
	}
	inspect := func(tag, format string) string {
		t.Helper()
		out, err := exec.Command("docker", "image", "inspect", tag, "--format", format).Output()
		if err != nil {
			t.Fatalf("docker image inspect %s: %v", tag, err)
		}
		return strings.TrimSpace(string(out))
	}
	build(plain, "")
	build(engine, "engine")
	build(shell, "shell")

	// The default image is unchanged: one layer (the engine and its aliases),
	// the engine as entrypoint, and no shell.
	const layers, entry = "{{json .RootFS.Layers}}", "{{json .Config.Entrypoint}}"
	if a, b := inspect(plain, layers), inspect(engine, layers); a != b || strings.Count(a, "sha256:") != 1 {
		t.Fatalf("plain build layers %s, --target engine layers %s: want the same single layer", a, b)
	}
	for _, tag := range []string{plain, engine, shell} {
		if got := inspect(tag, entry); got != `["/usr/local/bin/fake-engine"]` {
			t.Fatalf("%s entrypoint %s", tag, got)
		}
	}
	if out, err := exec.Command("docker", "run", "--rm", "--network", "none", "--entrypoint", "/bin/sh", engine, "-c", "true").CombinedOutput(); err == nil {
		t.Fatalf("the default image ran /bin/sh: %s", out)
	}

	// The shell image has a working shell and the same engine binaries.
	out, err := exec.Command("docker", "run", "--rm", "--network", "none", "--entrypoint", "/bin/sh", shell, "-c",
		"echo marker >/tmp/m && cat /tmp/m && ls /usr/local/bin").CombinedOutput()
	if err != nil {
		t.Fatalf("sh in the shell image: %v: %s", err, out)
	}
	for _, want := range []string{"marker", "fake-engine", "vllm", "sglang"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("shell image output lacks %q: %s", want, out)
		}
	}

	// It serves as the engine, and a shell can be opened in the live container.
	modelDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modelDir, "config.json"), []byte(`{"model_type":"qwen3"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := fmt.Sprint(listener.Addr().(*net.TCPAddr).Port)
	_ = listener.Close()
	container := "gpuworks-l3-sh-" + suffix
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", container).Run() })
	if out, err := exec.Command("docker", "run", "-d", "--network", "host", "--name", container, "-v", modelDir+":/model:ro", shell,
		"--model", "/model", "--port", port).CombinedOutput(); err != nil {
		t.Fatalf("start the shell image as an engine: %v: %s", err, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	healthy := false
	for ctx.Err() == nil && !healthy {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+port+"/health", nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			healthy = resp.StatusCode == http.StatusOK
			resp.Body.Close()
		}
		if !healthy {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !healthy {
		logs, _ := exec.Command("docker", "logs", container).CombinedOutput()
		t.Fatalf("the shell image never answered /health 200 within 30 s: %s", logs)
	}
	if out, err := exec.Command("docker", "exec", container, "sh", "-c", "echo exec-marker >>/tmp/log && cat /tmp/log").CombinedOutput(); err != nil || !strings.Contains(string(out), "exec-marker") {
		t.Fatalf("docker exec sh in the running engine: %v: %s", err, out)
	}
}
