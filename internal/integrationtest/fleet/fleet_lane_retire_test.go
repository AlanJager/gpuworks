package fleet

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/testenv"
)

// TestFleetLaneRetireCostsNoMoreThanClosing is the scale check of ADR 0096.
// The server drops every agent session at once (Hub.DropSessions, what a
// member that stops leading does), first for a fleet of agents from before
// the ADR (testenv.WithoutLaneRetire: data lane, no datalane.retire, so the
// server closes the lanes) and then for the same fleet of current agents
// (lanes retired, each told by a lane.retire stream). Both run in this one
// process on this one machine, one after the other, and are compared with
// each other only.
//
// Measured from the drop until every node has a data lane attached again:
// the time, the token-hash lookups the hub makes (store.NodeByTokenHash, one
// per ctrl handshake and one per data hello; counted with a query callback
// on the test's store), and the CPU seconds of this process. The fleet runs
// in-process, so that CPU is the server's and the agents' together. There is
// no cluster here: the agents' ctrl lanes are dropped too, as a direct
// connection's are, where a relay would keep them; that is the same in both
// runs.
//
// A retirement may cost a few more lookups than a close (a lane.retire may
// make an agent dial a data lane for a session that is already gone), so the
// retire run may be at most 10% plus 2 lookups, 25% plus half a second of
// reattach time and 25% plus half a CPU second above the baseline.
//
//	GPUWORKS_TEST_PERF=1 GPUWORKS_FLEET_NODES=200 go test -count=1 -v -timeout 40m ./internal/integrationtest/fleet/ -run '^TestFleetLaneRetireCostsNoMoreThanClosing$'
func TestFleetLaneRetireCostsNoMoreThanClosing(t *testing.T) {
	if os.Getenv("GPUWORKS_TEST_PERF") != "1" {
		t.Skip("fleet load case; set GPUWORKS_TEST_PERF=1 on an idle host to run (full command in the test's doc comment)")
	}
	nodeCount := EnvInt("GPUWORKS_FLEET_NODES", 200)
	requireFileDescriptors(t, 8*nodeCount+1024)
	var baseline, retire laneDropCost
	t.Run("close", func(t *testing.T) { baseline = measureLaneDrop(t, nodeCount, true) })
	t.Run("retire", func(t *testing.T) { retire = measureLaneDrop(t, nodeCount, false) })
	t.Logf("nodes=%d close: %s; retire: %s", nodeCount, baseline, retire)
	if retire.lookups > baseline.lookups+baseline.lookups/10+2 {
		t.Errorf("retiring made %d token-hash lookups, closing %d", retire.lookups, baseline.lookups)
	}
	if retire.reattach > baseline.reattach+baseline.reattach/4+500*time.Millisecond {
		t.Errorf("after retiring every data lane was back in %v, after closing in %v", retire.reattach, baseline.reattach)
	}
	if retire.cpu > baseline.cpu*1.25+0.5 {
		t.Errorf("retiring cost %.2f CPU seconds, closing %.2f", retire.cpu, baseline.cpu)
	}
}

type laneDropCost struct {
	reattach time.Duration
	lookups  int64
	cpu      float64
}

func (c laneDropCost) String() string {
	return fmt.Sprintf("data lanes back in %v, %d token-hash lookups, %.2f process CPU seconds", c.reattach.Round(time.Millisecond), c.lookups, c.cpu)
}

func measureLaneDrop(t *testing.T, nodeCount int, olderAgents bool) laneDropCost {
	t.Helper()
	env := testenv.NewOnDisk(t)
	var lookups atomic.Int64
	// Before any agent connects, so registering does not race a query.
	if err := env.Store().DB().Callback().Query().After("gorm:query").Register("fleet_lane_retire:token_lookups", func(db *gorm.DB) {
		if strings.Contains(db.Statement.SQL.String(), "token_hash") {
			lookups.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	options := []testenv.NodeOption{testenv.WithGPUs(1, testenv.GPUSpec{Model: "A100", VRAMMB: 81920}), testenv.WithDriverName("docker")}
	if olderAgents {
		options = append(options, testenv.WithoutLaneRetire())
	}
	uuids := make([]string, 0, nodeCount)
	for i := 0; i < nodeCount; i++ {
		node := env.AddNode(fmt.Sprintf("retire-%04d", i), options...)
		node.Driver.ShareEnginePorts()
		uuids = append(uuids, node.UUID)
	}
	h := env.Hub()
	allAttached := func(limit time.Duration) time.Duration {
		start := time.Now()
		for {
			missing := 0
			for _, uuid := range uuids {
				if h.DataLaneState(uuid) != "attached" {
					missing++
				}
			}
			if missing == 0 {
				return time.Since(start)
			}
			if time.Since(start) > limit {
				t.Fatalf("%d of %d nodes have no data lane after %v", missing, nodeCount, limit)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	allAttached(15 * time.Minute)
	time.Sleep(5 * time.Second) // the connect replays settle

	cpu0, lookups0 := processCPUSeconds(), lookups.Load()
	// Both paths take the lane off the session before DropSessions returns,
	// so from here "attached" means a new session's new lane.
	h.DropSessions()
	reattach := allAttached(10 * time.Minute)
	return laneDropCost{reattach: reattach, lookups: lookups.Load() - lookups0, cpu: processCPUSeconds() - cpu0}
}
