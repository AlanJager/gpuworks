package store

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// A broken log follow's entry that cannot be written is an error for the
// caller, not a silent loss, and an entry repeated for the same break folds
// into one line of the instance's timeline.
func TestRecordInstanceLogFollowReturnsAFailedWriteAndFoldsRepeats(t *testing.T) {
	st, err := Open(memdb.DSN(t, "instance_log_follow"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, err := st.RegisterNode("follow-node", HashToken("a"), "follow-node")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := st.CreateDeployment(&Deployment{Name: "follow", ServedName: "follow", ModelID: 1, NodeID: node.ID, State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&Instance{UUID: "inst-follow", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning}); err != nil {
		t.Fatal(err)
	}
	report := proto.InstanceLogFollow{UUID: "inst-follow", End: proto.LogtailEnd{Code: proto.ErrorLogFollowBroken, Runtime: "docker", Restarts: 3}}

	if err := st.db.Exec(`CREATE TRIGGER reject_log_entry BEFORE INSERT ON instance_events WHEN NEW.kind = 'log'
		BEGIN SELECT RAISE(ABORT, 'injected: the timeline entry is refused'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.RecordInstanceLogFollow(node.ID, report); err == nil {
		t.Fatal("an entry the database refused was reported as written")
	}
	if err := st.db.Exec(`DROP TRIGGER reject_log_entry`).Error; err != nil {
		t.Fatal(err)
	}

	// The agent reports once per break; one that restarted reports again.
	for i := 0; i < 3; i++ {
		report.End.Restarts = 3 + i
		if err := st.RecordInstanceLogFollow(node.ID, report); err != nil {
			t.Fatal(err)
		}
	}
	timeline, err := st.InTenant(dep.TenantID).InstanceTimeline("inst-follow", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var broken []InstanceEvent
	for _, ev := range timeline {
		if ev.Code == proto.ErrorLogFollowBroken {
			broken = append(broken, ev)
		}
	}
	if len(broken) != 1 || broken[0].Kind != EventKindLog || broken[0].Data != `{"restarts":5,"runtime":"docker"}` {
		t.Fatalf("timeline entries of the break = %+v, want one line with the newest count", broken)
	}
}
