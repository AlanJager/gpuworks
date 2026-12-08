package credentialrotation

import (
	"encoding/json"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// refusedRow is a launch on node refused for port, as the store keeps it.
func refusedRow(t *testing.T, uuid string, node uint, port int) store.Instance {
	t.Helper()
	raw, err := json.Marshal(proto.RuntimeFailure{Code: proto.ErrorEnginePortRefused, Port: port})
	if err != nil {
		t.Fatal(err)
	}
	return store.Instance{UUID: uuid, DeploymentID: 7, NodeID: node, State: proto.InstFailed, RuntimeFailure: string(raw)}
}

// TestResidencyPortRefusalByWhoHeldThePort holds the holder a refused port
// is put down to, one row of each kind.
//
//	go test ./internal/integrationtest/credentialrotation -count=1 -run '^TestResidency'
func TestResidencyPortRefusalByWhoHeldThePort(t *testing.T) {
	const port, self, stranger = 30001, 100, 200
	refused := refusedRow(t, "refused", 1, port)
	ours := func(pid int) bool { return pid == self }
	noListener := func(int) portListener { return portListener{} }
	listenerOf := func(pid int) func(int) portListener {
		return func(int) portListener {
			return portListener{line: "LISTEN 0 4096 *:30001 *:* users:((\"x\",pid=0,fd=3))", pid: pid}
		}
	}
	cases := []struct {
		name   string
		onNode []store.Instance
		listen func(int) portListener
		want   portHolder
	}{
		{"the server's own instance by its API port",
			[]store.Instance{{UUID: "owner", DeploymentID: 8, NodeID: 1, State: proto.InstRunning, APIPort: port}}, listenerOf(self), holderOwnInstance},
		{"the server's own instance by its other ports",
			[]store.Instance{{UUID: "owner", DeploymentID: 8, NodeID: 1, State: proto.InstRunning, APIPort: 30000, Ports: "[30000,30001]"}}, noListener, holderOwnInstance},
		{"an instance on another node is not on this node's port",
			[]store.Instance{{UUID: "elsewhere", DeploymentID: 8, NodeID: 2, State: proto.InstRunning, APIPort: port}}, listenerOf(self), holderHarness},
		{"a stopped instance holds no port",
			[]store.Instance{{UUID: "stopped", DeploymentID: 8, NodeID: 1, State: proto.InstStopped, APIPort: port}}, noListener, holderUnknown},
		{"the server's own instance still starting",
			[]store.Instance{{UUID: "owner", DeploymentID: 8, NodeID: 1, State: proto.InstStarting, APIPort: port}}, listenerOf(self), holderOwnInstance},
		{"another logical node in this test process", nil, listenerOf(self), holderHarness},
		{"a process outside the platform", nil, listenerOf(stranger), holderOutside},
		{"a listener ss shows without a pid", nil, listenerOf(0), holderOutside},
		{"nobody", nil, noListener, holderUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := classifyRefusal(refused, port, append(c.onNode, refused), c.listen, ours)
			if r.holder != c.want {
				t.Fatalf("holder %d (%s), want %d", r.holder, r.seen, c.want)
			}
			for _, other := range c.onNode {
				if other.NodeID != 1 && !strings.Contains(r.seen, other.UUID+" on node 2") {
					t.Fatalf("the record %q does not name %s, given the same port on node 2", r.seen, other.UUID)
				}
			}
		})
	}
}

// TestResidencyPortRefusalVerdict holds what refusals make of a C13 subtest
// that passed its own checks: the server's own port fails it, any other
// holder makes it NO-DATA, never a pass, and no refusal leaves it a pass.
func TestResidencyPortRefusalVerdict(t *testing.T) {
	if noData, err := refusalVerdict(nil); err != nil || len(noData) != 0 {
		t.Fatalf("no refusal: %v %v, want a pass", noData, err)
	}
	others := []portRefusal{{uuid: "a", holder: holderHarness}, {uuid: "b", holder: holderOutside}, {uuid: "c", holder: holderUnknown}}
	noData, err := refusalVerdict(others)
	if err != nil || len(noData) != 3 {
		t.Fatalf("harness, outside and unknown: %v %v, want three NO-DATA records", noData, err)
	}
	for i, prefix := range []string{"harness: ", "environment: ", "holder unknown: "} {
		if !strings.HasPrefix(noData[i], prefix) {
			t.Errorf("record %d = %q, want it to start %q", i, noData[i], prefix)
		}
	}
	if noData, err := refusalVerdict(append(others, portRefusal{uuid: "d", holder: holderOwnInstance})); err == nil || noData != nil {
		t.Fatalf("with the server's own port: %v %v, want a failure and no NO-DATA", noData, err)
	}
}

// TestResidencyOnlyAPortRefusalIsLeftOut holds that C13 leaves out only a
// failed row with no container refused for its port; every other row counts.
func TestResidencyOnlyAPortRefusalIsLeftOut(t *testing.T) {
	refused := refusedRow(t, "refused", 1, 30001)
	if port, ok := refusedPort(refused); !ok || port != 30001 {
		t.Fatalf("a refused launch: %d %v, want port 30001", port, ok)
	}
	withContainer := refused
	withContainer.ContainerID = "ctr"
	inUse := refused
	raw, _ := json.Marshal(proto.RuntimeFailure{Code: proto.ErrorEnginePortInUse, Port: 30001})
	inUse.RuntimeFailure = string(raw)
	running := store.Instance{UUID: "running", State: proto.InstRunning, APIPort: 30001}
	for name, inst := range map[string]store.Instance{"a row with a container": withContainer, "another failure": inUse, "a running row": running} {
		if _, ok := refusedPort(inst); ok {
			t.Errorf("%s is left out of the pair's instances", name)
		}
	}
}

// TestResidencyOurProcessIsThisTestAndItsChildren holds the harness check:
// this test process and a process it started are ours, init is not.
func TestResidencyOurProcessIsThisTestAndItsChildren(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc, which only Linux has")
	}
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	if !ourProcess(os.Getpid()) || !ourProcess(child.Process.Pid) {
		t.Fatalf("this process (%d) and its child (%d) are not ours", os.Getpid(), child.Process.Pid)
	}
	if ourProcess(1) {
		t.Fatal("init is ours")
	}
}
