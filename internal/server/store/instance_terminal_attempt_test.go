package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

const (
	endedContainer   = "1111111111111111111111111111111111111111111111111111111111111111"
	runningContainer = "2222222222222222222222222222222222222222222222222222222222222222"
)

// observedContainer is the observation the agent sends for a container it
// started or adopted, as collectRuntimeObservation fills it.
func observedContainer(id string) *proto.InstanceRuntimeObservation {
	return &proto.InstanceRuntimeObservation{
		Runtime: "docker",
		Container: proto.RuntimeContainerObservation{
			Status: proto.ObservationObserved, ObservedAtUnixMS: 1, ContainerID: id,
			Entrypoint: []string{}, Cmd: []string{}, Args: []string{}, Env: map[string]string{}, Mounts: []proto.RuntimeMountObservation{}, Devices: []string{},
		},
		Image:   proto.RuntimeImageObservation{Status: proto.ObservationUnknown, Reason: proto.ObservationReasonNotCollected, Entrypoint: []string{}, Cmd: []string{}, Env: map[string]string{}, Volumes: []string{}},
		Process: proto.RuntimeProcessObservation{Status: proto.ObservationUnknown, Reason: proto.ObservationReasonNotCollected},
	}
}

// restartedInstance is the row after the desired-state replay restarted the
// instance on a new session: the new container's observation and the running
// report the agent sends for it, whose container_id is the instance's
// container name (health.go reports the handle Run returned).
func restartedInstance(t *testing.T, st *Store, uuid string) (*Instance, uint) {
	t.Helper()
	node := Node{UUID: "node-" + uuid, Name: uuid}
	if err := st.DB().Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	inst, err := st.CreateInstance(&Instance{UUID: uuid, NodeID: node.ID, State: proto.InstPending})
	if err != nil {
		t.Fatal(err)
	}
	for _, report := range []proto.InstanceStatus{
		{UUID: uuid, RuntimeObservation: observedContainer(runningContainer)},
		{UUID: uuid, State: proto.InstRunning, ContainerID: "gpuworks-" + uuid[:12], DirectAddr: "127.0.0.1:8000"},
	} {
		if err := st.UpdateInstanceStatusFromNode(node.ID, report); err != nil {
			t.Fatal(err)
		}
	}
	return inst, node.ID
}

func terminalReport(uuid, state, container string) proto.InstanceStatus {
	report := proto.InstanceStatus{UUID: uuid, State: state, ContainerID: container}
	if state == proto.InstFailed {
		report.Message = "container exited while running (code 3)"
		report.RuntimeFailure = &proto.RuntimeFailure{Code: proto.ErrorContainerExited, Phase: proto.PhaseServing}
	}
	return report
}

// terminalEvents is the instance's status events that recorded state.
func terminalEvents(t *testing.T, st *Store, inst *Instance, state string) []map[string]any {
	t.Helper()
	events, err := st.InstanceEvents(inst.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range events {
		var params map[string]any
		if ev.Kind != "state" || json.Unmarshal([]byte(ev.Data), &params) != nil {
			continue
		}
		if params["state"] == state {
			out = append(out, params)
		}
	}
	return out
}

// A failed or stopped report queued in an ended session can be written after
// the replay restarted the instance on the new session. It names the
// container it ended, which is not the one the row now holds: the row stays
// running, and the report is kept as its timeline event with its reason
// (ADR 0110 decision 9, G9). The same report naming the row's container ends
// it as before.
func TestLateTerminalReportOfAnEarlierContainerLeavesTheRestartedRow(t *testing.T) {
	for _, state := range []string{proto.InstFailed, proto.InstStopped} {
		t.Run(state, func(t *testing.T) {
			st, err := Open(memdb.DSN(t, "late-terminal-"+state), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			uuid := "late-" + state + "-0123456789"
			inst, nodeID := restartedInstance(t, st, uuid)

			if err := st.UpdateInstanceStatusFromNode(nodeID, terminalReport(uuid, state, endedContainer)); err != nil {
				t.Fatal(err)
			}
			got, _ := st.InstanceByUUID(uuid)
			if got.State != proto.InstRunning || got.FailedAt != nil || got.RuntimeFailure != "" || got.DirectAddr != "127.0.0.1:8000" {
				t.Fatalf("an earlier container's %s report changed the restarted row: state=%q failed_at=%v failure=%q addr=%q", state, got.State, got.FailedAt, got.RuntimeFailure, got.DirectAddr)
			}
			events := terminalEvents(t, st, inst, state)
			if len(events) != 1 || events[0]["container_id"] != endedContainer {
				t.Fatalf("%s events = %+v, want the late report recorded once with its container", state, events)
			}
			if state == proto.InstFailed && EventFailure(events[0]) == nil {
				t.Fatalf("the late failure's reason was not recorded: %+v", events[0])
			}

			if err := st.UpdateInstanceStatusFromNode(nodeID, terminalReport(uuid, state, runningContainer)); err != nil {
				t.Fatal(err)
			}
			got, _ = st.InstanceByUUID(uuid)
			if got.State != state {
				t.Fatalf("the running container's %s report left the row %q", state, got.State)
			}
			if state == proto.InstFailed && (got.FailedAt == nil || got.RuntimeFailure == "") {
				t.Fatalf("the running container's failure was not recorded: %+v", got)
			}
		})
	}
}

// The comparison is with what the row already holds and nothing else: a
// report naming the row's container_id (an agent that names its container by
// the handle it ran), a report naming no container (a launch that failed
// before it had one) and a row with no observed container all end the row as
// before. A row the server already took out of service is not guarded.
func TestTerminalReportAppliesWhenTheRowCannotTellAttemptsApart(t *testing.T) {
	st, err := Open(memdb.DSN(t, "terminal-untold"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for name, tc := range map[string]struct {
		observe   bool
		namesRow  bool
		state     string
		container string
		want      string
	}{
		"names the row's container_id": {observe: true, namesRow: true, state: proto.InstFailed, want: proto.InstFailed},
		"names no container":           {observe: true, state: proto.InstFailed, want: proto.InstFailed},
		"row has no observation":       {state: proto.InstFailed, container: endedContainer, want: proto.InstFailed},
		"stopped without a container":  {observe: true, state: proto.InstStopped, want: proto.InstStopped},
	} {
		t.Run(name, func(t *testing.T) {
			uuid := strings.NewReplacer(" ", "-", "'", "").Replace(name) + "-0123456789"
			node := Node{UUID: "node-" + uuid, Name: uuid}
			if err := st.DB().Create(&node).Error; err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateInstance(&Instance{UUID: uuid, NodeID: node.ID, State: proto.InstPending}); err != nil {
				t.Fatal(err)
			}
			containerName := "gpuworks-" + uuid[:12]
			reports := []proto.InstanceStatus{{UUID: uuid, State: proto.InstRunning, ContainerID: containerName}}
			if tc.observe {
				reports = append([]proto.InstanceStatus{{UUID: uuid, RuntimeObservation: observedContainer(runningContainer)}}, reports...)
			}
			container := tc.container
			if tc.namesRow {
				container = containerName
			}
			reports = append(reports, terminalReport(uuid, tc.state, container))
			for _, report := range reports {
				if err := st.UpdateInstanceStatusFromNode(node.ID, report); err != nil {
					t.Fatal(err)
				}
			}
			if got, _ := st.InstanceByUUID(uuid); got.State != tc.want {
				t.Fatalf("state = %q, want %q", got.State, tc.want)
			}
		})
	}
}

// The comparison is part of the UPDATE: a report decided against a row that
// a newer container's observation replaced between the read and the write is
// not written, and the report is decided again against a fresh read, where it
// is an earlier container's report.
func TestLateTerminalReportLosesToAnObservationWrittenAfterItsRead(t *testing.T) {
	st, err := Open(memdb.DSN(t, "late-terminal-race"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	uuid := "late-race-0123456789"
	node := Node{UUID: "node-race", Name: "race"}
	if err := st.DB().Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	inst, err := st.CreateInstance(&Instance{UUID: uuid, NodeID: node.ID, State: proto.InstPending})
	if err != nil {
		t.Fatal(err)
	}
	for _, report := range []proto.InstanceStatus{
		{UUID: uuid, RuntimeObservation: observedContainer(endedContainer)},
		{UUID: uuid, State: proto.InstRunning, ContainerID: "gpuworks-" + uuid[:12]},
	} {
		if err := st.UpdateInstanceStatusFromNode(node.ID, report); err != nil {
			t.Fatal(err)
		}
	}
	stale, _ := st.InstanceByUUID(uuid)
	// The new session's agent restarted the instance in between.
	if err := st.UpdateInstanceStatusFromNode(node.ID, proto.InstanceStatus{UUID: uuid, RuntimeObservation: observedContainer(runningContainer)}); err != nil {
		t.Fatal(err)
	}
	late := terminalReport(uuid, proto.InstFailed, endedContainer)
	if err := st.updateInstanceStatus(stale, late); !errors.Is(err, errInstanceAttemptMoved) {
		t.Fatalf("a write decided on a replaced row returned %v, want errInstanceAttemptMoved", err)
	}
	if got, _ := st.InstanceByUUID(uuid); got.State != proto.InstRunning {
		t.Fatalf("a write decided on a replaced row failed the restarted row: %q", got.State)
	}
	reads := 0
	if err := st.applyInstanceStatusRead(func() (*Instance, error) {
		reads++
		if reads == 1 {
			return stale, nil
		}
		return st.InstanceByUUID(uuid)
	}, late); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.InstanceByUUID(uuid); got.State != proto.InstRunning || reads != 2 {
		t.Fatalf("state = %q after %d reads, want running after one reread", got.State, reads)
	}
	if events := terminalEvents(t, st, inst, proto.InstFailed); len(events) != 1 {
		t.Fatalf("failed events = %+v, want the late report recorded once", events)
	}
}
