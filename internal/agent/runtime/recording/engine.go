package recording

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/engines"
)

// WithEngine makes the driver start the fake engine binary (test/fake-engine)
// for every serving container it runs, on the API port the container's
// command names and with the model it mounts, so a process test's instances
// pass their health checks and answer through the gateway. A rank of a
// multi-node launch gets one too, with the launch's group flags, so its ranks
// rendezvous over the network the way the engine's do; any other container
// without an API port (port 0, or no port) gets none. The engine is stopped
// with the container, and a container whose engine exited is reported exited
// with the engine's status.
func (d *Driver) WithEngine(bin string) *Driver {
	d.mu.Lock()
	d.engineBin = bin
	d.mu.Unlock()
	return d
}

var (
	portFlag   = regexp.MustCompile(`--port[= ]+'?([0-9]+)`)
	servedFlag = regexp.MustCompile(`--served-model-name[= ]+'?([^'\s]+)`)
	// metricsFlag is the port a template that declares api.metrics.port:
	// separate hands its engine for the metrics endpoint.
	metricsFlag = regexp.MustCompile(`--metrics-port[= ]+'?([0-9]+)`)
	nnodesFlag  = flagPattern("--nnodes")
	// sglangCommand and vllmCommand say which engine a command runs; any
	// other command (a callable launcher) keeps the SGLang dialect the fake
	// engine has always been started in.
	sglangCommand = regexp.MustCompile(`(^|[\s/])sglang(\.launch_server|\s+serve)\b`)
	vllmCommand   = regexp.MustCompile(`(^|[\s/])vllm\s+serve\b`)
)

// groupValueFlags are the flags a multi-node rank's fake engine is given
// as the command gave them: the group it belongs to, where its leader
// listens, and the parallel sizes every rank must agree on. Each engine's
// own spellings are listed; the fake engine refuses the other's.
var groupValueFlags = []string{
	"--nnodes", "--node-rank", "--master-addr", "--master-port",
	"--distributed-executor-backend", "--data-parallel-backend",
	"--dist-init-addr", "--nccl-init-addr", "--host",
	"--tensor-parallel-size", "--pipeline-parallel-size", "--data-parallel-size",
	"--tp-size", "--tp", "--pp-size", "--pp", "--dp-size", "--dp",
	"-tp", "-pp", "-dp",
}

var groupBoolFlags = []string{"--headless", "--enable-metrics"}

func flagPattern(flag string) *regexp.Regexp {
	return regexp.MustCompile(`(?:^|\s)` + regexp.QuoteMeta(flag) + `(?:=|\s+)'?([^'\s]+)`)
}

var (
	groupValuePatterns = func() map[string]*regexp.Regexp {
		out := map[string]*regexp.Regexp{}
		for _, flag := range groupValueFlags {
			out[flag] = flagPattern(flag)
		}
		return out
	}()
	groupBoolPatterns = func() map[string]*regexp.Regexp {
		out := map[string]*regexp.Regexp{}
		for _, flag := range groupBoolFlags {
			out[flag] = regexp.MustCompile(`(?:^|\s)` + regexp.QuoteMeta(flag) + `(?:\s|'|$)`)
		}
		return out
	}()
)

// engineProc is a started fake engine and, once it ended, how.
type engineProc struct {
	cmd      *exec.Cmd
	log      string
	done     chan struct{}
	exitCode int
}

func (p *engineProc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// dialectOf is the engine a command runs.
func dialectOf(command string) string {
	if vllmCommand.MatchString(command) && !sglangCommand.MatchString(command) {
		return engines.VLLM
	}
	return engines.SGLang
}

// multiNode says the command launches one rank of a group of several nodes.
func multiNode(command string) bool {
	match := nnodesFlag.FindStringSubmatch(command)
	return match != nil && match[1] != "1"
}

// startEngineLocked starts the fake engine for a container. The command is
// read as text: a manual command is one shell script, an engine command an
// argv, and both name the port and served name as flags.
func (d *Driver) startEngineLocked(id string, spec runtime.WorkloadSpec) error {
	command := strings.Join(append(append([]string(nil), spec.Entrypoint...), spec.Cmd...), " ")
	group := multiNode(command)
	port := ""
	if match := portFlag.FindStringSubmatch(command); match != nil {
		port = match[1]
	}
	if !group && (port == "" || port == "0") {
		return nil
	}
	model := ""
	for _, mount := range spec.Mounts {
		if _, err := os.Stat(filepath.Join(mount.Source, "config.json")); err == nil {
			model = mount.Source
			break
		}
	}
	if model == "" {
		return fmt.Errorf("recording runtime: %s mounts no model directory for the fake engine", spec.Name)
	}
	dialect := dialectOf(command)
	var args []string
	if dialect == engines.VLLM {
		args = []string{"--dialect", engines.VLLM, "--model", model}
	} else {
		args = []string{"--dialect", engines.SGLang, "launch_server", "--model-path", model}
	}
	if port != "" {
		args = append(args, "--port", port)
	}
	if served := servedFlag.FindStringSubmatch(command); served != nil {
		args = append(args, "--served-model-name", served[1])
	}
	if metrics := metricsFlag.FindStringSubmatch(command); metrics != nil && metrics[1] != "0" {
		args = append(args, "--metrics-port", metrics[1])
	}
	if group {
		args = append(args, groupArgs(command)...)
	}
	d.stopEngineLocked(id)
	cmd := exec.Command(d.engineBin, args...)
	proc := &engineProc{cmd: cmd, done: make(chan struct{})}
	if dir := filepath.Dir(d.path); dir != "" {
		proc.log = filepath.Join(dir, "engine-"+spec.Name+".log")
		log, err := os.Create(proc.log)
		if err == nil {
			cmd.Stdout, cmd.Stderr = log, log
			defer log.Close()
		}
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("recording runtime: start fake engine: %w", err)
	}
	d.engines[id] = proc
	go func() {
		err := cmd.Wait()
		proc.exitCode = exitStatus(err)
		close(proc.done)
	}()
	return nil
}

// groupArgs are a multi-node command's group flags, in a fixed order.
func groupArgs(command string) []string {
	var out []string
	for _, flag := range groupValueFlags {
		if match := groupValuePatterns[flag].FindStringSubmatch(command); match != nil {
			out = append(out, flag, match[1])
		}
	}
	for _, flag := range groupBoolFlags {
		if groupBoolPatterns[flag].MatchString(command) {
			out = append(out, flag)
		}
	}
	return out
}

// exitStatus is the status a container runtime reports for a main process
// that ended with err: its exit code, or 128 plus the signal that killed it.
func exitStatus(err error) int {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return 0
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return exit.ExitCode()
}

func (d *Driver) stopEngineLocked(id string) {
	if proc := d.engines[id]; proc != nil && proc.cmd.Process != nil && !proc.exited() {
		_ = proc.cmd.Process.Kill()
	}
	delete(d.engines, id)
}

// engineEndedLocked reports a container whose fake engine exited on its own:
// a container's state is its main process's.
func (d *Driver) engineEndedLocked(id string) (int, bool) {
	proc := d.engines[id]
	if proc == nil || !proc.exited() {
		return 0, false
	}
	return proc.exitCode, true
}

// engineLog is what a container's fake engine printed, if it had one: the
// last tail lines when tail is positive, as a runtime's logs --tail gives.
func (d *Driver) engineLog(nameOrID string, tail int) io.ReadCloser {
	d.mu.Lock()
	proc := d.engines[containerID(nameOrID)]
	d.mu.Unlock()
	if proc == nil || proc.log == "" {
		return nil
	}
	data, err := os.ReadFile(proc.log)
	if err != nil {
		return nil
	}
	if tail > 0 {
		lines := strings.SplitAfter(string(data), "\n")
		if lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		if len(lines) > tail {
			data = []byte(strings.Join(lines[len(lines)-tail:], ""))
		}
	}
	return io.NopCloser(strings.NewReader(string(data)))
}
