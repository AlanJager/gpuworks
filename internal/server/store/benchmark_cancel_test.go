package store

import (
	"testing"

	"gorm.io/gorm"
)

// TestCancelBenchmarkRunAnswersTheStateItEndedTheRunFrom holds what the
// cancel handler stops by: the state the run was ended from, pending for a
// run stored before it had a state, and "" with no event for a run that had
// ended already.
//
//	go test -tags tenantguard ./internal/server/store -run '^TestCancelBenchmarkRunAnswersTheStateItEndedTheRunFrom$'
func TestCancelBenchmarkRunAnswersTheStateItEndedTheRunFrom(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	holder := createRun(t, s, BenchmarkRun{Name: "holder", LoadOrigin: "server"}, BenchmarkConflictQueue)
	queued := createRun(t, s, BenchmarkRun{Name: "queued", LoadOrigin: "server"}, BenchmarkConflictQueue)
	running := createRun(t, s, BenchmarkRun{Name: "running", LoadOrigin: "node-a"}, BenchmarkConflictRefuse)
	empty := createRun(t, s, BenchmarkRun{Name: "empty", LoadOrigin: "node-b"}, BenchmarkConflictRefuse)
	null := createRun(t, s, BenchmarkRun{Name: "null", LoadOrigin: "node-c"}, BenchmarkConflictRefuse)
	for id, state := range map[uint]any{running.ID: "running", empty.ID: "", null.ID: nil} {
		if err := s.db.Exec("UPDATE benchmark_runs SET state = ? WHERE id = ?", state, id).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name string
		id   uint
		want string
	}{
		{"queued", queued.ID, "queued"},
		{"pending", holder.ID, "pending"},
		{"running", running.ID, "running"},
		{"stored with an empty state", empty.ID, "pending"},
		{"stored with no state", null.ID, "pending"},
		{"ended already", holder.ID, ""},
	} {
		a := testAudit
		a.Mark = NewAuditMark()
		from, err := s.InTenant(DefaultTenantID).CancelBenchmarkRun(a, c.id, "canceled by user")
		if err != nil || from != c.want {
			t.Fatalf("%s: from %q err %v, want %q", c.name, from, err, c.want)
		}
		if run, _ := s.InTenant(DefaultTenantID).GetBenchmarkRun(c.id); run.State != "canceled" {
			t.Fatalf("%s: state %q, want canceled", c.name, run.State)
		}
		events, unchanged := 1, false
		if c.want == "" {
			events, unchanged = 0, true
		}
		if a.Mark.Committed() != events || a.Mark.Unchanged() != unchanged {
			t.Fatalf("%s: %d events, unchanged %v; want %d, %v", c.name, a.Mark.Committed(), a.Mark.Unchanged(), events, unchanged)
		}
	}
}

// TestCancelBenchmarkRunEndsARunThatMovedFromTheStateItRead moves a queued
// run to pending between the cancel's read and its write: the write ends
// nothing, the cancel reads again and ends the run from pending, with one
// event.
//
//	go test -tags tenantguard ./internal/server/store -run '^TestCancelBenchmarkRunEndsARunThatMovedFromTheStateItRead$'
func TestCancelBenchmarkRunEndsARunThatMovedFromTheStateItRead(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	createRun(t, s, BenchmarkRun{Name: "holder", LoadOrigin: "server"}, BenchmarkConflictQueue)
	queued := createRun(t, s, BenchmarkRun{Name: "queued", LoadOrigin: "server"}, BenchmarkConflictQueue)
	moved := false
	if err := s.db.Callback().Update().Before("gorm:update").Register("test:admit_between", func(db *gorm.DB) {
		if moved || db.Statement.Table != "benchmark_runs" {
			return
		}
		moved = true
		if err := db.Session(&gorm.Session{NewDB: true}).Exec("UPDATE benchmark_runs SET state = 'pending' WHERE id = ?", queued.ID).Error; err != nil {
			t.Error(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer s.db.Callback().Update().Remove("test:admit_between")
	a := testAudit
	a.Mark = NewAuditMark()
	from, err := s.InTenant(DefaultTenantID).CancelBenchmarkRun(a, queued.ID, "canceled by user")
	if err != nil || from != "pending" || !moved {
		t.Fatalf("from %q err %v moved %v, want pending after the move", from, err, moved)
	}
	if run, _ := s.InTenant(DefaultTenantID).GetBenchmarkRun(queued.ID); run.State != "canceled" {
		t.Fatalf("state %q, want canceled", run.State)
	}
	if a.Mark.Committed() != 1 {
		t.Fatalf("%d events, want 1", a.Mark.Committed())
	}
}
