package credentialrotation

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A launch refused because its host port was taken starts nothing. The
// server retries it on other ports, and the failed row stays so the next
// allocation avoids that port (docs/adr/0029). C13 leaves such a row out of
// the pair's instances, so who held the port decides what the row tells:
//   - another instance of the platform on the same node that holds or is
//     about to hold its ports (any state but stopped, failed or pending
//     removal): the server handed out a port it already uses, and the row
//     fails;
//   - this test process or a process it started: the logical nodes share
//     the host's port space, which real nodes do not, so it says nothing
//     about the product (NO-DATA, harness);
//   - any other process: the build machine, not the product (NO-DATA,
//     environment);
//   - nobody found: unknown, never a pass (NO-DATA).
//
// A NO-DATA row passes its subtest and logs one line "NO-DATA C13 <record>"
// per refusal. The cell is judged NO-DATA from that line, neither passed nor
// failed.

// portHolder is who held a host port when a launch was refused for it.
type portHolder int

const (
	holderUnknown portHolder = iota
	holderOwnInstance
	holderHarness
	holderOutside
)

// portRefusal is one refused launch, with its holder read when the row was
// first seen.
type portRefusal struct {
	uuid       string
	deployment uint
	node       uint
	port       int
	holder     portHolder
	seen       string
	at         time.Time
}

func (r portRefusal) String() string {
	return fmt.Sprintf("instance %s of deployment %d on node %d was refused host port %d; first seen at %s, held by %s",
		r.uuid, r.deployment, r.node, r.port, r.at.Format("15:04:05.000"), r.seen)
}

// refusedPort is the port of a launch refused for a taken host port: a
// failed row with no container whose failure is ENGINE_PORT_REFUSED.
func refusedPort(inst store.Instance) (int, bool) {
	if inst.State != proto.InstFailed || inst.ContainerID != "" {
		return 0, false
	}
	f := inst.Failure()
	if f == nil || f.Code != proto.ErrorEnginePortRefused {
		return 0, false
	}
	return f.Port, true
}

// holdsPort reports whether inst holds port or was given it to hold: any
// state but stopped, failed or pending removal.
func holdsPort(inst store.Instance, port int) bool {
	switch inst.State {
	case proto.InstStopped, proto.InstFailed, proto.InstPendingRemoval:
		return false
	}
	if inst.APIPort == port {
		return true
	}
	var ports []int
	_ = json.Unmarshal([]byte(inst.Ports), &ports)
	return slices.Contains(ports, port)
}

// portListener is a process listening on a host port, as ss shows it.
type portListener struct {
	line string
	pid  int
}

// classifyRefusal reads who held the refused port: an instance on the same
// node first, then the host's listener. all is every instance the store
// has; those on other nodes given the same port are named in the record.
func classifyRefusal(inst store.Instance, port int, all []store.Instance, listen func(port int) portListener, ours func(pid int) bool) portRefusal {
	r := portRefusal{uuid: inst.UUID, deployment: inst.DeploymentID, node: inst.NodeID, port: port}
	var elsewhere []string
	for _, other := range all {
		if other.UUID == inst.UUID || !holdsPort(other, port) {
			continue
		}
		if other.NodeID == inst.NodeID {
			r.holder, r.seen = holderOwnInstance, fmt.Sprintf("instance %s of deployment %d on the same node (%s)", other.UUID, other.DeploymentID, other.State)
			return r
		}
		elsewhere = append(elsewhere, fmt.Sprintf("%s on node %d (%s)", other.UUID, other.NodeID, other.State))
	}
	switch l := listen(port); {
	case l.line == "":
		r.seen = "nobody found (no instance on that node holding the port, no listener)"
	case l.pid != 0 && ours(l.pid):
		r.holder, r.seen = holderHarness, "another logical node on the same host (harness): "+l.line
	default:
		r.holder, r.seen = holderOutside, "a process outside the platform: "+l.line
	}
	if len(elsewhere) > 0 {
		r.seen += "; given the same port on other nodes: " + strings.Join(elsewhere, ", ")
	}
	return r
}

// refusalVerdict is what the refusals seen so far make of a C13 subtest that
// passed its own checks: a failure when the server handed out a port its own
// instance holds, else one NO-DATA record per other refusal.
func refusalVerdict(refusals []portRefusal) (noData []string, fail error) {
	var own []string
	for _, r := range refusals {
		switch r.holder {
		case holderOwnInstance:
			own = append(own, r.String())
		case holderHarness:
			noData = append(noData, "harness: "+r.String())
		case holderOutside:
			noData = append(noData, "environment: "+r.String())
		default:
			noData = append(noData, "holder unknown: "+r.String())
		}
	}
	if len(own) > 0 {
		return nil, fmt.Errorf("the server handed out a port its own instance holds: %s", strings.Join(own, "; "))
	}
	return noData, nil
}

// portRefusals records each refused launch once, classified when first seen.
type portRefusals struct {
	mu   sync.Mutex
	seen map[string]portRefusal
}

// note classifies inst's refusal the first time it is seen.
func (p *portRefusals) note(t testing.TB, st *store.Store, inst store.Instance) {
	port, ok := refusedPort(inst)
	if !ok {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.seen[inst.UUID]; ok {
		return
	}
	all, err := st.ListInstances()
	if err != nil {
		t.Logf("C13: list the instances: %v", err)
	}
	r := classifyRefusal(inst, port, all, hostListener, ourProcess)
	r.at = time.Now()
	if p.seen == nil {
		p.seen = map[string]portRefusal{}
	}
	p.seen[inst.UUID] = r
	t.Logf("C13: port refusal first seen: %s", r)
}

// all is every refusal seen so far, in the order of their uuids.
func (p *portRefusals) all() []portRefusal {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]portRefusal, 0, len(p.seen))
	for _, r := range p.seen {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b portRefusal) int { return strings.Compare(a.uuid, b.uuid) })
	return out
}

// judge ends a C13 subtest: it notes any refused row of the pair its reads
// did not meet, then fails the subtest on a port the server's own instance
// holds, or logs NO-DATA for the others. A subtest that already failed
// keeps its failure.
func (p *portRefusals) judge(t *testing.T, st *store.Store, ids ...uint) {
	t.Helper()
	if t.Failed() {
		return
	}
	var live []uint
	for _, id := range ids {
		if id != 0 {
			live = append(live, id)
		}
	}
	all, err := st.InstancesForDeployments(live)
	if err != nil {
		t.Errorf("C13: instances of the pair: %v", err)
		return
	}
	for _, inst := range all {
		p.note(t, st, inst)
	}
	noData, err := refusalVerdict(p.all())
	if err != nil {
		t.Error(err)
		return
	}
	for _, rec := range noData {
		t.Logf("NO-DATA C13 %s", rec)
	}
}

var ssPID = regexp.MustCompile(`pid=(\d+)`)

// hostListener is the host's listener on port, as `ss -ltnp` shows it.
func hostListener(port int) portListener {
	out, err := exec.Command("ss", "-Hltnp", "sport", "= :"+strconv.Itoa(port)).Output()
	if err != nil {
		return portListener{}
	}
	l := portListener{line: strings.Join(strings.Fields(strings.TrimSpace(string(out))), " ")}
	if m := ssPID.FindStringSubmatch(l.line); m != nil {
		l.pid, _ = strconv.Atoi(m[1])
	}
	return l
}

// ourProcess reports whether pid is this test process or one it started.
func ourProcess(pid int) bool {
	self := os.Getpid()
	for i := 0; i < 64 && pid > 1; i++ {
		if pid == self {
			return true
		}
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			return false
		}
		// The command name is in parentheses and may hold spaces; the
		// parent pid is the second field after it.
		s := string(stat)
		fields := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
		if len(fields) < 2 {
			return false
		}
		if pid, err = strconv.Atoi(fields[1]); err != nil {
			return false
		}
	}
	return false
}
