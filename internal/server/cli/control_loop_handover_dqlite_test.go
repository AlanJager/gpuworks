//go:build linux && dqlite && hamatrix

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// handoverEvent is one way a member stops leading. apply makes it happen to
// leader and brings every member back, as the hosts' service managers and
// operators do; moves says the leadership must end up on another member.
type handoverEvent struct {
	name  string
	moves bool
	apply func(t *testing.T, c *handoverCluster, leader *clusterServeMember)
}

// handoverEvents are the ways leadership ends that three serve processes on
// one host can reproduce. A normal stop of the leader (SIGTERM) waits on an
// election here; a stopping leader that hands over first is GWKS-765.
var handoverEvents = []handoverEvent{
	{name: "E4t planned lead transfer", moves: true, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		target := c.followersOf(leader)[0]
		response, err := app.ClusterUpgradeStep(background(), target.cfg(), enrollment.ClusterUpgradeLead, time.Minute)
		if err != nil || response.Refused != "" || response.Error != "" {
			t.Fatalf("lead on %s: %v (refused %q, error %q)", target.name, err, response.Refused, response.Error)
		}
		// The step returns when the database leadership has moved; the old
		// leader's process learns it from its next observation, so wait for
		// another member to lead before judging the handover.
		c.eventually(t, "another member leading", time.Minute, func() bool {
			for _, m := range c.followersOf(leader) {
				if _, leads := m.leadsNow(); leads {
					return true
				}
			}
			return false
		})
	}},
	{name: "E4 unplanned election, database process frozen", moves: true, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		// The leader's database process stops answering until another
		// member has taken over, as a storage stall or a lost scheduler slice
		// long enough for an election does.
		pid := leader.helperPID(t)
		freeze(t, pid)
		defer thaw(t, pid)
		c.eventually(t, "another member leading", time.Minute, func() bool {
			for _, m := range c.followersOf(leader) {
				if _, leads := m.leadsNow(); leads {
					return true
				}
			}
			return false
		})
	}},
	{name: "E15 server process frozen for 2 s", apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		leader.frozen.Store(true)
		freeze(t, leader.server.Process.Pid)
		time.Sleep(2 * time.Second)
		thaw(t, leader.server.Process.Pid)
		leader.frozen.Store(false)
	}},
	{name: "E3 leader killed, agents on a follower", moves: true, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		c.pinAgents(t, c.followersOf(leader)[0])
		c.kill(t, leader)
		c.leadership(t, c.followersOf(leader), 2*time.Minute)
		c.restart(t, leader)
	}},
	{name: "E3r leader killed, agents on the leader", moves: true, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		c.pinAgents(t, leader)
		c.kill(t, leader)
		c.leadership(t, c.followersOf(leader), 2*time.Minute)
		c.restart(t, leader)
	}},
	{name: "E14 database process killed", moves: true, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		// The server exits when its database process does (E8's exit 75
		// takes the same path: cluster.helperDied), and is started again.
		c.helperKill(t, leader)
		c.leadership(t, c.followersOf(leader), 2*time.Minute)
		c.restart(t, leader)
	}},
	{name: "E9 two members down for 2 min", apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		down := c.followersOf(leader)
		for _, m := range down {
			c.kill(t, m)
		}
		// Alone, the leader loses its majority and its term ends; nothing
		// leader-only runs anywhere until a majority is back.
		c.eventually(t, "the lone leader's term ending", time.Minute, func() bool { return !leader.termNow() })
		time.Sleep(2 * time.Minute)
		if leader.termNow() {
			t.Fatalf("%s runs a term without a majority", leader.name)
		}
		for _, m := range down {
			c.restart(t, m)
		}
	}},
	{name: "E9s all stopped, staggered start", apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		for _, m := range c.members {
			c.kill(t, m)
		}
		// One member back alone has no majority and runs no term.
		c.launch(leader)
		time.Sleep(20 * time.Second)
		if leader.termNow() {
			t.Fatalf("%s runs a term alone", leader.name)
		}
		c.launch(c.followersOf(leader)[0])
		time.Sleep(40 * time.Second)
		c.launch(c.followersOf(leader)[1])
		for _, m := range c.members {
			m.awaitStatus(t, "/healthz", http.StatusOK, 3*time.Minute)
		}
	}},
	{name: "E10 rolling restart, lead step before the leader", moves: true, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		for _, m := range c.followersOf(leader) {
			stopped(t, m)
			c.restart(t, m)
			c.leadership(t, nil, 2*time.Minute)
		}
		target := c.followersOf(leader)[0]
		response, err := app.ClusterUpgradeStep(background(), target.cfg(), enrollment.ClusterUpgradeLead, time.Minute)
		if err != nil || response.Refused != "" || response.Error != "" {
			t.Fatalf("lead on %s: %v (refused %q, error %q)", target.name, err, response.Refused, response.Error)
		}
		c.leadership(t, nil, 2*time.Minute)
		stopped(t, leader)
		c.restart(t, leader)
	}},
	{name: "E10m upgrade with a migration window", moves: false, apply: func(t *testing.T, c *handoverCluster, leader *clusterServeMember) {
		// The followers, then the leader, are replaced by a build with one
		// migration more; the leader's replacement is a plain stop, since
		// `lead` is refused to a member whose program is ahead of the
		// schema. Business closes from the second replacement until the
		// window finishes.
		newer := []string{handoverNewerBuildEnv + "=1"}
		for _, m := range append(c.followersOf(leader), leader) {
			stopped(t, m)
			m.env = newer
			c.restart(t, m)
		}
		for _, action := range []string{enrollment.ClusterUpgradeBegin, enrollment.ClusterUpgradeMigrate, enrollment.ClusterUpgradeFinish} {
			c.upgradeStep(t, action)
		}
	}},
}

// handoverOpenCells are the cells a known defect fails today, keyed
// "<event>/<row>" (handoverCell), with the ticket that tracks it. A listed
// cell is not skipped: its outcome must be the defect's behaviour (the work
// still syncing when its wait ends, or a lost term outliving the drain
// limit) or a pass, and the test logs which. The listed defects are races
// that a run hits or misses, so a pass alone does not prove a fix; the fix
// carries its own deterministic test and removes its entries here. Any
// other failure of a listed cell, and any failure of an unlisted cell,
// fails the test.
var handoverOpenCells = map[string]string{
	// The image copy driven by the process that died stays syncing: the
	// node inventory keeps refreshing the row, so neither the stall watch
	// nor the resume acts on it.
	"E14/C8": "GWKS-778",
	"E9s/C8": "GWKS-778",
	// The end of the term cancels the operator's model copy and records no
	// outcome; the row stays syncing and a retry returns it unchanged. Any
	// way a term ends can do it; these are the events it was seen on.
	"E4t/C7":  "GWKS-779",
	"E15/C7":  "GWKS-779",
	"E9/C7":   "GWKS-779",
	"E10/C7":  "GWKS-779",
	"E10m/C7": "GWKS-779",
	// A leader left without a majority (two members down, or a rolling
	// restart that takes a second member while the first is still coming
	// back): the lost term's workers stay blocked in database reads on
	// contexts the term does not cancel.
	"E9/" + handoverDrain:  "GWKS-784",
	"E9s/" + handoverDrain: "GWKS-784",
	"E10/" + handoverDrain: "GWKS-784",
}

// handoverDrain is the open-cell row of the drain check, which is the
// event's and not one row's.
const handoverDrain = "drain"

// errStillSyncing is the outcome of in-flight work whose row was still
// syncing when its wait ended.
var errStillSyncing = errors.New("still syncing")

// handoverCell is the open-list key of row under ev: the event's code, a
// slash and the row.
func handoverCell(ev handoverEvent, row string) string {
	return strings.Fields(ev.name)[0] + "/" + row
}

// upgradeStep runs one step of a cluster upgrade on the database leader,
// asking every member until the leader takes it; a step refused because a
// member has not reported its new migration list yet is asked again.
func (c *handoverCluster) upgradeStep(t *testing.T, action string) {
	t.Helper()
	var last string
	for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		for _, m := range c.members {
			response, err := app.ClusterUpgradeStep(background(), m.cfg(), action, time.Minute)
			if err != nil {
				last = fmt.Sprintf("%s on %s: %v", action, m.name, err)
				continue
			}
			if !response.Leader {
				continue
			}
			if response.Refused != "" || response.Error != "" {
				last = fmt.Sprintf("%s on %s: refused %q, error %q (phase %s)", action, m.name, response.Refused, response.Error, response.Phase)
				continue
			}
			t.Logf("%s on %s: phase %s, applied %d+%d of %d+%d", action, m.name, response.Phase, response.Applied, response.AppliedExtensions, response.Known, response.KnownExtensions)
			return
		}
	}
	t.Fatalf("the upgrade step %s did not run within 3 minutes: %s", action, last)
}

// Every way a member stops leading moves the leader-only control loops to
// exactly one member and they carry on there without doing anything twice.
// Three `gpuworks serve` members with their real database processes run two
// nodes whose agents (the agent's own code, the recording runtime and the
// fake engine) reach the cluster through one entry, as through a VIP. For
// each event the test:
//
//   - asks for a second replica of the watched deployment just before the
//     event, so the placement is in flight while the leadership changes;
//   - waits until one member names itself leader with its leadership term
//     running and no other member runs one (the term runs every leader-only
//     worker, businessWorkerPlan; TestALeaderChangeMovesEveryLeaderOnlyWorker
//     proves a term is all of them) and, when the event moves the
//     leadership, that the old leader's surviving process ended its term;
//   - requires the deployment to end with exactly the two replicas, the
//     first one kept, every one running, and the agents running exactly
//     their containers: no duplicate replica, no orphan container;
//   - requires no member's term to have outlived the drain limit;
//   - starts a model download, a model copy and an image copy between the
//     nodes just before the event, and requires each to end complete, or
//     failed in a way one operator retry completes, one more allowed for
//     each further leader change (inflightWork, retryAllowed);
//   - then checks each row's work under the new leader (rowProbes).
//
// The cells a known defect fails are listed in handoverOpenCells with their
// tickets; there the test accepts the defect's behaviour or a pass and logs
// which.
//
// Rows whose work this harness cannot drive (PD, multi-node, storage, Agent
// upgrades, cloud providers, usage report) are not claimed here; a server
// benchmark has its own test (TestAServerBenchmarkDoesNotOutliveTheMemberThatDroveIt).
//
// The matrix takes more than an hour, so it has a tag of its own and the
// clustered engine suite (make test-dqlite-engine) does not run it.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags=dqlite,nosqlite3,hamatrix ./internal/server/cli -count=1 -timeout 90m -run '^TestEveryControllerHandsOverOnEveryWayLeadershipEnds$'
func TestEveryControllerHandsOverOnEveryWayLeadershipEnds(t *testing.T) {
	// The open list names cells by event code; check it before the cluster
	// is built, so a stale entry costs nothing.
	codes := map[string]string{}
	for _, ev := range handoverEvents {
		code := handoverCell(ev, "")
		if other, dup := codes[code]; dup {
			t.Fatalf("events %q and %q share the code %s", other, ev.name, code)
		}
		codes[code] = ev.name
	}
	rows := append([]string{handoverDrain}, inflightRows(&handoverCluster{})...)
	for cell := range handoverOpenCells {
		known := false
		for _, ev := range handoverEvents {
			for _, row := range rows {
				known = known || handoverCell(ev, row) == cell
			}
		}
		if !known {
			t.Fatalf("handoverOpenCells lists %s, which no event and row of this test is", cell)
		}
	}
	c := newHandoverCluster(t)
	model := c.handoverModel(t)
	watched, err := c.deploy(t, model, "handover-watched")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.settled(t, map[uint]int{watched: 1}, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	probes := c.rowProbes(model, watched)
	// Every run reports each listed cell's outcome, so a defect that stops
	// reproducing shows rather than passing silently.
	defer func() {
		cells := make([]string, 0, len(handoverOpenCells))
		for cell := range handoverOpenCells {
			cells = append(cells, cell)
		}
		sort.Strings(cells)
		for _, cell := range cells {
			o := c.openOutcomes[cell]
			if o == nil {
				o = &openOutcome{}
			}
			t.Logf("open cell %s (%s): reproduced %d, not reproduced %d", cell, handoverOpenCells[cell], o.reproduced, o.notReproduced)
		}
	}()
	for _, ev := range handoverEvents {
		if !t.Run(ev.name, func(t *testing.T) { c.handover(t, ev, watched, probes) }) {
			// A failed event can leave the cluster where the next one
			// proves nothing: bring it back before going on.
			c.recover(t, watched)
		}
	}
}

// handover runs one event and checks what it must leave behind.
func (c *handoverCluster) handover(t *testing.T, ev handoverEvent, watched uint, probes []probe) {
	leader := c.leadership(t, nil, 3*time.Minute)
	before, err := c.settled(t, map[uint]int{watched: 1}, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s leads; the watched deployment runs %v", leader.name, before.uuids(watched))
	since := time.Now()
	drained := map[*clusterServeMember]int{}
	for _, m := range c.members {
		drained[m] = m.recordedSince(termDrain, since)
	}
	if err := c.try(http.MethodPut, fmt.Sprintf("/api/v1/deployments/%d/replicas", watched), map[string]any{"replicas": 2}, 0, nil); err != nil {
		t.Fatalf("scale to 2: %v", err)
	}
	checks := map[string]func(*testing.T) error{}
	for _, w := range c.inflightWork() {
		checks[w.row] = w.begin(t)
	}
	ev.apply(t, c, leader)
	next := c.leadership(t, nil, 3*time.Minute)
	t.Logf("%s leads after the event", next.name)
	if ev.moves && next == leader {
		c.dumpTerms(t)
		t.Fatalf("%s still leads after %s", leader.name, ev.name)
	}
	if next != leader && leader.running() && !leader.began.After(since) && leader.recordedSince(termStop, since) == 0 {
		c.dumpTerms(t)
		t.Fatalf("%s lost the leadership to %s and its log records no end of its term", leader.name, next.name)
	}
	c.agentsOnline(t, 3*time.Minute)
	grown, err := c.settled(t, map[uint]int{watched: 2}, 3*time.Minute)
	if err != nil {
		c.dumpTerms(t)
		t.Fatalf("the replica asked for before the event: %v", err)
	}
	for _, kept := range before.uuids(watched) {
		if !slices.Contains(grown.uuids(watched), kept) {
			t.Fatalf("the replica that ran before the event (%s) was replaced: %v", kept, grown.uuids(watched))
		}
	}
	if created, err := c.createdSince(watched, since); err != nil || created != 1 {
		c.dumpTerms(t)
		t.Fatalf("the deployment's timeline records %d instances created for the one replica asked for (%v)", created, err)
	}
	if err := c.try(http.MethodPut, fmt.Sprintf("/api/v1/deployments/%d/replicas", watched), map[string]any{"replicas": 1}, 0, nil); err != nil {
		t.Fatalf("scale back to 1: %v", err)
	}
	if _, err := c.settled(t, map[uint]int{watched: 1}, 3*time.Minute); err != nil {
		t.Fatalf("scaled back to 1: %v", err)
	}
	for _, w := range c.inflightWork() {
		t.Run(w.row, func(t *testing.T) {
			err := checks[w.row](t)
			if open := handoverOpenCells[handoverCell(ev, w.row)]; open != "" {
				switch {
				case err == nil:
					c.noteOpen(handoverCell(ev, w.row), false)
					t.Logf("%s not reproduced on %s: the work completed", open, handoverCell(ev, w.row))
				case errors.Is(err, errStillSyncing):
					c.noteOpen(handoverCell(ev, w.row), true)
					t.Logf("%s reproduced on %s: %v", open, handoverCell(ev, w.row), err)
				default:
					c.dumpTerms(t)
					t.Fatalf("%s is open for %s, which leaves the work syncing, but it failed otherwise: %v", open, handoverCell(ev, w.row), err)
				}
				return
			}
			if err != nil {
				c.dumpTerms(t)
				t.Fatal(err)
			}
		})
	}
	for _, p := range probes {
		t.Run(p.row, func(t *testing.T) {
			if err := p.check(t, since); err != nil {
				c.dumpTerms(t)
				t.Fatal(err)
			}
		})
	}
	overran := 0
	for _, m := range c.members {
		if n := m.recordedSince(termDrain, since); n > drained[m] {
			overran += n - drained[m]
			if handoverOpenCells[handoverCell(ev, handoverDrain)] == "" {
				t.Errorf("%s: a lost term outlived the drain limit %d times", m.name, n-drained[m])
			}
		}
	}
	if open := handoverOpenCells[handoverCell(ev, handoverDrain)]; open != "" {
		c.noteOpen(handoverCell(ev, handoverDrain), overran > 0)
		if overran == 0 {
			t.Logf("%s not reproduced on %s: every lost term drained within the limit", open, handoverCell(ev, handoverDrain))
		} else {
			t.Logf("%s reproduced on %s: a lost term outlived the drain limit %d times", open, handoverCell(ev, handoverDrain), overran)
		}
	}
	if final := c.leadership(t, nil, time.Minute); final != next {
		t.Logf("the leadership moved again during the checks: %s -> %s", next.name, final.name)
	}
}

// recover brings every member back and the watched deployment to one
// replica after a failed event.
func (c *handoverCluster) recover(t *testing.T, watched uint) {
	t.Helper()
	for _, m := range c.members {
		if m.frozen.Load() {
			thaw(t, m.server.Process.Pid)
			m.frozen.Store(false)
		}
		if m.server != nil && m.running() {
			if pid := childNamed(m.server.Process.Pid, "gpuworks-dqlite"); pid != 0 {
				_ = syscall.Kill(pid, syscall.SIGCONT)
			}
			continue
		}
		c.restart(t, m)
	}
	c.leadership(t, nil, 3*time.Minute)
	_ = c.try(http.MethodPut, fmt.Sprintf("/api/v1/deployments/%d/replicas", watched), map[string]any{"replicas": 1}, 0, nil)
	if _, err := c.settled(t, map[uint]int{watched: 1}, 3*time.Minute); err != nil {
		t.Logf("after recovering: %v", err)
	}
}

// newHandoverCluster is three serve members, an entry in front of them, and
// two nodes of two cards each.
func newHandoverCluster(t *testing.T) *handoverCluster {
	t.Helper()
	members := newThreeMemberServeCluster(t)
	c := &handoverCluster{root: t, members: members}
	var addresses []string
	for _, m := range members {
		addresses = append(addresses, m.http)
	}
	c.entry = newHandoverEntry(t, addresses)
	t.Cleanup(func() { c.keepLogsOnFailure(t) })
	c.token = c.login(t)
	c.addAgent(t, "handover-a", 2, engineRange(t))
	c.addAgent(t, "handover-b", 2, engineRange(t))
	return c
}

// login signs in on whichever member answers: a cluster that was ready may
// refuse business for a moment while it settles its first leadership.
func (c *handoverCluster) login(t *testing.T) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": "admin", "password": majorityTestPassword})
	var token, last string
	c.eventually(t, "a login", 2*time.Minute, func() bool {
		for _, m := range c.members {
			response, err := http.Post("http://"+m.http+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
			if err != nil {
				last = err.Error()
				continue
			}
			var login struct {
				Token string `json:"token"`
			}
			err = json.NewDecoder(response.Body).Decode(&login)
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK && err == nil && login.Token != "" {
				token = login.Token
				return true
			}
			last = fmt.Sprintf("%s: %d", m.name, response.StatusCode)
		}
		return false
	})
	if token == "" {
		t.Fatalf("no login: %s", last)
	}
	return token
}

// keepLogsOnFailure copies the members' server logs and the agents' logs out
// of the test's temporary directory when the test failed, which is removed
// after it.
func (c *handoverCluster) keepLogsOnFailure(t *testing.T) {
	if !t.Failed() {
		return
	}
	kept, err := os.MkdirTemp("", "gpuworks-handover-logs-")
	if err != nil {
		t.Logf("the members' logs are not kept: %v", err)
		return
	}
	for _, m := range c.members {
		for _, path := range m.logs() {
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			_ = os.WriteFile(filepath.Join(kept, m.name+"-"+filepath.Base(path)), data, 0o600)
		}
	}
	for _, a := range c.agents {
		if data, err := os.ReadFile(filepath.Join(a.stateDir, "agent.log")); err == nil {
			_ = os.WriteFile(filepath.Join(kept, a.name+"-agent.log"), data, 0o600)
		}
	}
	t.Logf("the members' and agents' logs are kept in %s", kept)
}

// engineRange is an engine port range of a node's own: the server hands each
// node's engines ports from that node's range, and two nodes on one test
// host need ranges of their own. testenv.ReserveEnginePorts claims it for the
// whole machine, below the kernel's ephemeral ports, so no other process
// takes one of its ports while the test runs (ENGINE_PORT_REFUSED).
func engineRange(t *testing.T) proto.PortRange {
	t.Helper()
	start, end := testenv.ReserveEnginePorts(t)
	return proto.PortRange{Start: start, End: end}
}
