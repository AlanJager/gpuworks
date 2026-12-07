package recording

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
)

// The agent asks after a container by its name; the driver answers for the
// id Run returned as well.
func TestStatusByNameOrID(t *testing.T) {
	d := New(filepath.Join(t.TempDir(), "launch.json"))
	id, err := d.Run(context.Background(), runtime.WorkloadSpec{Name: "gpuworks-abc", Image: "img"})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{id, "gpuworks-abc"} {
		st, _ := d.Status(context.Background(), key)
		if !st.Exists || !st.Running {
			t.Fatalf("status(%s) = %+v", key, st)
		}
	}
	if err := d.Stop(context.Background(), "gpuworks-abc"); err != nil {
		t.Fatal(err)
	}
	if st, _ := d.Status(context.Background(), id); !st.Exists || st.Running {
		t.Fatalf("stopped status = %+v", st)
	}
	if err := d.Remove(context.Background(), "gpuworks-abc"); err != nil {
		t.Fatal(err)
	}
	if st, _ := d.Status(context.Background(), id); st.Exists {
		t.Fatalf("removed status = %+v", st)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// A serving container gets the fake engine on the port its manual command
// names; a container without an API port (port 0) that is no multi-node rank
// gets none; stopping the container stops it.
func TestFakeEngineFollowsTheContainer(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-engine")
	build := exec.Command("go", "build", "-o", bin, "gpuworks.ai/gpuworks/test/fake-engine")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fake engine: %v\n%s", err, out)
	}
	model := filepath.Join(dir, "model")
	if err := os.MkdirAll(model, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(model, "config.json"), []byte(`{"model_type":"qwen3"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d := New(filepath.Join(dir, "launch.json")).WithEngine(bin)
	port := freePort(t)
	script := fmt.Sprintf("set -eu\nexec python3 -m sglang.launch_server --port %d --served-model-name 'glm-5.3'", port)
	spec := runtime.WorkloadSpec{Name: "gpuworks-leader", Image: "img", Entrypoint: []string{"/bin/sh"}, Cmd: []string{"-c", script},
		Mounts: []runtime.Mount{{Source: model, Target: "/model", ReadOnly: true}}}
	if _, err := d.Run(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	healthy := false
	for i := 0; i < 100 && !healthy; i++ {
		if resp, err := http.Get(url); err == nil {
			healthy = resp.StatusCode == http.StatusOK
			resp.Body.Close()
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !healthy {
		t.Fatal("the fake engine never answered on the container's port")
	}
	portless := spec
	portless.Name, portless.Cmd = "gpuworks-portless", []string{"-c", "exec python3 -m sglang.launch_server --port 0"}
	if _, err := d.Run(context.Background(), portless); err != nil {
		t.Fatal(err)
	}
	if len(d.engines) != 1 {
		t.Fatalf("engines = %d, want only the serving container's", len(d.engines))
	}
	if err := d.Stop(context.Background(), "gpuworks-leader"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if _, err := http.Get(url); err != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the fake engine outlived its container")
}

// A command that hands the engine a metrics port (--metrics-port, which is
// what a template declaring api.metrics.port: separate does) gets the fake
// engine's /metrics on that port alone: the API port answers 404 for it, and a
// command without the flag keeps /metrics on the API port as before. This is
// the stand-in the process tests scrape.
func TestFakeEngineServesMetricsOnTheMetricsPortOnly(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-engine")
	build := exec.Command("go", "build", "-o", bin, "gpuworks.ai/gpuworks/test/fake-engine")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fake engine: %v\n%s", err, out)
	}
	model := filepath.Join(dir, "model")
	if err := os.MkdirAll(model, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(model, "config.json"), []byte(`{"model_type":"qwen3"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d := New(filepath.Join(dir, "launch.json")).WithEngine(bin)
	status := func(port int, path string) int {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
		if err != nil {
			return 0
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	waitFor := func(port int) {
		t.Helper()
		for i := 0; i < 200; i++ {
			if status(port, "/health") == http.StatusOK {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("the fake engine never answered on %d", port)
	}
	run := func(name, flags string) {
		t.Helper()
		script := "exec python3 -m sglang.launch_server " + flags
		spec := runtime.WorkloadSpec{Name: name, Image: "img", Entrypoint: []string{"/bin/sh"}, Cmd: []string{"-c", script},
			Mounts: []runtime.Mount{{Source: model, Target: "/model", ReadOnly: true}}}
		if _, err := d.Run(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
	}
	apiPort, metricsPort, plainPort := freePort(t), freePort(t), freePort(t)
	run("gpuworks-own-metrics", fmt.Sprintf("--port %d --metrics-port %d", apiPort, metricsPort))
	run("gpuworks-plain", fmt.Sprintf("--port %d", plainPort))
	waitFor(apiPort)
	waitFor(plainPort)
	for i := 0; i < 200 && status(metricsPort, "/metrics") != http.StatusOK; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if got := status(metricsPort, "/metrics"); got != http.StatusOK {
		t.Fatalf("metrics port /metrics = %d, want 200", got)
	}
	if got := status(metricsPort, "/v1/models"); got != http.StatusNotFound {
		t.Fatalf("metrics port serves more than /metrics: /v1/models = %d", got)
	}
	if got := status(apiPort, "/metrics"); got != http.StatusNotFound {
		t.Fatalf("API port /metrics = %d, want 404 when the engine has a metrics port", got)
	}
	if got := status(apiPort, "/v1/models"); got != http.StatusOK {
		t.Fatalf("API port /v1/models = %d", got)
	}
	if got := status(plainPort, "/metrics"); got != http.StatusOK {
		t.Fatalf("a launch without a metrics port: API port /metrics = %d, want 200", got)
	}
	for _, name := range []string{"gpuworks-own-metrics", "gpuworks-plain"} {
		if err := d.Stop(context.Background(), name); err != nil {
			t.Fatal(err)
		}
	}
}

func buildFakeEngine(t *testing.T) (bin, model string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "fake-engine")
	build := exec.Command("go", "build", "-o", bin, "gpuworks.ai/gpuworks/test/fake-engine")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fake engine: %v\n%s", err, out)
	}
	model = filepath.Join(dir, "model")
	if err := os.MkdirAll(model, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(model, "config.json"), []byte(`{"model_type":"qwen3"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return bin, model
}

func waitExited(t *testing.T, d *Driver, name string) runtime.Status {
	t.Helper()
	for i := 0; i < 200; i++ {
		st, err := d.Status(context.Background(), name)
		if err != nil {
			t.Fatal(err)
		}
		if st.Exists && !st.Running {
			return st
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("%s never exited", name)
	return runtime.Status{}
}

// The ranks of a two-node vLLM launch, on two drivers standing for two
// nodes: each gets a fake engine with its group flags, the head serves once
// the headless worker joined, and a worker whose engine dies takes the head
// down with it. Each container then reports exited with its engine's status
// (137 for the killed worker, as a runtime reports SIGKILL), drops out of
// the running list, and its logs are what its engine printed.
func TestFakeEngineRanksFormAGroupAndFailTogether(t *testing.T) {
	bin, model := buildFakeEngine(t)
	apiPort, masterPort := freePort(t), freePort(t)
	group := fmt.Sprintf("--tensor-parallel-size 1 --pipeline-parallel-size 2 --distributed-executor-backend mp --nnodes 2 --node-rank %%d --master-addr 127.0.0.1 --master-port %d", masterPort)
	mounts := []runtime.Mount{{Source: model, Target: "/model", ReadOnly: true}}
	headNode := New(filepath.Join(t.TempDir(), "launch.json")).WithEngine(bin)
	workerNode := New(filepath.Join(t.TempDir(), "launch.json")).WithEngine(bin)
	t.Cleanup(func() {
		_ = headNode.Remove(context.Background(), "gpuworks-head")
		_ = workerNode.Remove(context.Background(), "gpuworks-worker")
	})
	head := runtime.WorkloadSpec{Name: "gpuworks-head", Image: "img", Entrypoint: []string{"vllm", "serve", "/model"}, Mounts: mounts, HostNetwork: true,
		Cmd: append([]string{"--served-model-name", "group", "--host", "0.0.0.0", "--port", fmt.Sprint(apiPort)}, strings.Fields(fmt.Sprintf(group, 0))...)}
	worker := runtime.WorkloadSpec{Name: "gpuworks-worker", Image: "img", Entrypoint: []string{"vllm", "serve", "/model"}, Mounts: mounts, HostNetwork: true,
		Cmd: append(strings.Fields(fmt.Sprintf(group, 1)), "--headless")}
	if _, err := headNode.Run(context.Background(), head); err != nil {
		t.Fatal(err)
	}
	if _, err := workerNode.Run(context.Background(), worker); err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/v1/models", apiPort)
	served := false
	for i := 0; i < 200 && !served; i++ {
		if resp, err := http.Get(url); err == nil {
			served = resp.StatusCode == http.StatusOK
			resp.Body.Close()
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !served {
		t.Fatal("the head never served once its worker was started")
	}
	for _, d := range []*Driver{headNode, workerNode} {
		if running, _ := d.RunningContainers(context.Background()); len(running) != 1 {
			t.Fatalf("running = %v", running)
		}
	}
	workerNode.mu.Lock()
	proc := workerNode.engines[containerID("gpuworks-worker")]
	workerNode.mu.Unlock()
	if err := proc.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if st := waitExited(t, workerNode, "gpuworks-worker"); st.ExitCode != 137 {
		t.Fatalf("killed worker status = %+v, want exit 137", st)
	}
	if st := waitExited(t, headNode, "gpuworks-head"); st.ExitCode != 1 {
		t.Fatalf("head status after losing its worker = %+v, want exit 1", st)
	}
	if running, _ := headNode.RunningContainers(context.Background()); len(running) != 0 {
		t.Fatalf("an exited container is still running: %v", running)
	}
	logs, err := headNode.Logs(context.Background(), "gpuworks-head", false, 2)
	if err != nil {
		t.Fatal(err)
	}
	tail, _ := io.ReadAll(logs)
	if lines := strings.Split(strings.TrimRight(string(tail), "\n"), "\n"); len(lines) != 2 || !strings.Contains(string(tail), "lost node rank 1") {
		t.Fatalf("the head's last two log lines = %q, want them to end with the lost rank", tail)
	}
}

// The command's engine decides the dialect, and a multi-node rank is handed
// its group flags as the command spelled them; nothing else of the command
// is passed on.
func TestGroupArgsAndDialect(t *testing.T) {
	sglang := "exec python3 -m sglang.launch_server --model-path /model --tp-size 4 --host 0.0.0.0 --port 0 --nnodes 2 --node-rank 1 --dist-init-addr 10.0.0.1:29500 --enable-metrics --mem-fraction-static 0.8"
	if got := dialectOf(sglang); got != "sglang" {
		t.Fatalf("dialect = %s", got)
	}
	if !multiNode(sglang) || multiNode("vllm serve /model --nnodes 1") || multiNode("vllm serve /model") {
		t.Fatal("multi-node detection")
	}
	want := "--nnodes 2 --node-rank 1 --dist-init-addr 10.0.0.1:29500 --host 0.0.0.0 --tp-size 4 --enable-metrics"
	if got := strings.Join(groupArgs(sglang), " "); got != want {
		t.Fatalf("sglang group args = %q, want %q", got, want)
	}
	vllm := "vllm serve /model --tensor-parallel-size=2 -pp 2 --distributed-executor-backend mp --nnodes 2 --node-rank 1 --headless --master-addr 10.0.0.1 --master-port 29500 --gpu-memory-utilization 0.9"
	if got := dialectOf(vllm); got != "vllm" {
		t.Fatalf("dialect = %s", got)
	}
	want = "--nnodes 2 --node-rank 1 --master-addr 10.0.0.1 --master-port 29500 --distributed-executor-backend mp --tensor-parallel-size 2 -pp 2 --headless"
	if got := strings.Join(groupArgs(vllm), " "); got != want {
		t.Fatalf("vllm group args = %q, want %q", got, want)
	}
	if got := dialectOf("/opt/launcher --port 9000"); got != "sglang" {
		t.Fatalf("a callable launcher's dialect = %s, want the default sglang", got)
	}
}
