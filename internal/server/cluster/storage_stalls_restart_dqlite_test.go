//go:build linux && dqlite

package cluster

import (
	"testing"
	"time"
)

// Every database process the server starts writes its role records into the
// one window of the server process: a process started again in place keeps
// the evidence its predecessor left, and the warning stands across it.
func TestStorageStallsWindowOutlivesARestartedDatabaseProcess(t *testing.T) {
	s, clock, _ := newTestStalls(t)
	previous := processStorageStalls
	processStorageStalls = s
	t.Cleanup(func() { processStorageStalls = previous })
	over := roleLinePrefix + "at=1 event=health trigger=interval election_timeout_ms=750 log_write_max_ms=1900 loop_late_max_ms=3\n"

	first := &cappedStderr{}
	if _, err := first.Write([]byte(over)); err != nil {
		t.Fatal(err)
	}
	clock.advance(time.Minute)
	if _, err := first.Write([]byte(over)); err != nil {
		t.Fatal(err)
	}
	// The process exits and the supervisor starts another: a new stderr.
	clock.advance(time.Minute)
	second := &cappedStderr{}
	if _, err := second.Write([]byte(over)); err != nil {
		t.Fatal(err)
	}
	if got := s.report(); !got.Firing || got.OverMinutes != 3 {
		t.Fatalf("after a restart in place: %+v, want the third over minute to fire", got)
	}
	if first.String() != "" || second.String() != "" {
		t.Fatalf("role records reached the startup diagnostics: %q %q", first.String(), second.String())
	}
}
