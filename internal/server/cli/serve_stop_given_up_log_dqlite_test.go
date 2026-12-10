//go:build linux && dqlite

package cli

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// What the member stopped without a majority logged about the calls its stop
// gave up, read by TestServeStopWithoutAMajorityExitsCleanly and its
// slow-storage variant.

// givenUpCalls is the stop's summary of the calls it gave up.
type givenUpCalls struct {
	writesNotSent, writesOutcomeUnknown, readsNotSent int
}

// stopSummary reads the stop's summary line from logged, and whether there
// is one.
func stopSummary(logged string) (givenUpCalls, bool) {
	for _, line := range strings.Split(logged, "\n") {
		if !strings.Contains(line, `msg="the stopping member gave up database calls`) {
			continue
		}
		var calls givenUpCalls
		for _, field := range strings.Fields(line) {
			for prefix, count := range map[string]*int{"writes_not_sent=": &calls.writesNotSent,
				"writes_outcome_unknown=": &calls.writesOutcomeUnknown, "reads_not_sent=": &calls.readsNotSent} {
				if v, ok := strings.CutPrefix(field, prefix); ok {
					*count, _ = strconv.Atoi(v)
				}
			}
		}
		return calls, true
	}
	return givenUpCalls{}, false
}

// firstGivenUp is the earliest time of the lines of logged that carry the
// error of a call the stop gave up waiting for a leader
// (cluster.ErrStopNotSent), and whether there is one. Loggers on several
// goroutines can write their lines a few milliseconds out of order, so the
// earliest is taken over all of them, not the first in the file.
func firstGivenUp(logged string) (time.Time, bool) {
	var first time.Time
	found := false
	for _, line := range strings.Split(logged, "\n") {
		if !strings.Contains(line, cluster.ErrStopNotSent.Error()) {
			continue
		}
		field, ok := strings.CutPrefix(strings.Fields(line)[0], "time=")
		if !ok {
			continue
		}
		if at, err := time.Parse(time.RFC3339Nano, field); err == nil && (!found || at.Before(first)) {
			first, found = at, true
		}
	}
	return first, found
}

// The first call given up is the earliest line that carries the stop's
// error, even where a logger wrote it after a later one.
//
//	go test -tags dqlite,nosqlite3 ./internal/server/cli -count=1 -run '^TestFirstGivenUpIsTheEarliestLine$'
func TestFirstGivenUpIsTheEarliestLine(t *testing.T) {
	cut := cluster.ErrStopNotSent.Error()
	logged := strings.Join([]string{
		`time=2026-12-10T14:00:05.020+08:00 level=WARN msg="read failed" err="` + cut + `"`,
		`time=2026-12-10T14:00:05.001+08:00 level=INFO msg="unrelated"`,
		`time=2026-12-10T14:00:05.004+08:00 level=WARN msg="flush failed" err="` + cut + `"`,
		`time=2026-12-10T14:00:05.011+08:00 level=WARN msg="route read failed" err="` + cut + `"`,
	}, "\n")
	got, ok := firstGivenUp(logged)
	want := time.Date(2026, 12, 10, 14, 0, 5, 4_000_000, time.FixedZone("", 8*3600))
	if !ok || !got.Equal(want) {
		t.Fatalf("firstGivenUp = %s, %v; want %s", got, ok, want)
	}
	if _, ok := firstGivenUp(`time=2026-12-10T14:00:05.001+08:00 level=INFO msg="unrelated"`); ok {
		t.Fatal("firstGivenUp found a call given up in a log without one")
	}
}
