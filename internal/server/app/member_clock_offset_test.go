package app

import (
	"strconv"
	"testing"
	"time"
)

// feedMemberClock gives the verdict the offsets in order against leader and
// returns the result.
func feedMemberClock(t *testing.T, c *memberClock, leader uint64, offsets ...time.Duration) *memberClock {
	t.Helper()
	at := time.Unix(1_800_000_000, 0).UTC()
	for _, offset := range offsets {
		c = c.next(leader, memberClockSample{offset: offset, uncertainty: 3 * time.Millisecond}, at)
	}
	return c
}

func repeatOffset(offset time.Duration, n int) []time.Duration {
	out := make([]time.Duration, n)
	for i := range out {
		out[i] = offset
	}
	return out
}

// Decision 12: closed beyond 30 s, still closed at 10 s once closed, open
// again only at 5 s or less; from ok, 10 s is a warning only.
func TestMemberClockHysteresisClosesAboveHardLimitAndReopensWithinSoft(t *testing.T) {
	c := feedMemberClock(t, nil, 1, repeatOffset(31*time.Second, 3)...)
	if !c.closed() || c.level != memberClockClosed {
		t.Fatalf("31 s: level %q, want closed", c.level)
	}
	c = feedMemberClock(t, c, 1, repeatOffset(10*time.Second, 5)...)
	if !c.closed() || c.offset != 10*time.Second {
		t.Fatalf("corrected part way to 10 s: level %q offset %v, want closed at 10s", c.level, c.offset)
	}
	c = feedMemberClock(t, c, 1, repeatOffset(5*time.Second, 3)...)
	if c.closed() || c.level != memberClockOK {
		t.Fatalf("5 s after closed: level %q, want ok", c.level)
	}
	c = feedMemberClock(t, c, 1, repeatOffset(10*time.Second, 3)...)
	if c.closed() || c.level != memberClockWarn {
		t.Fatalf("10 s from ok: level %q, want warn", c.level)
	}
	// Slow by as much as fast closes the same way.
	if c := feedMemberClock(t, nil, 1, repeatOffset(-31*time.Second, 3)...); !c.closed() {
		t.Fatalf("-31 s: level %q, want closed", c.level)
	}
	// Exactly at the hard limit is not beyond it.
	if c := feedMemberClock(t, nil, 1, repeatOffset(30*time.Second, 3)...); c.level != memberClockWarn {
		t.Fatalf("30 s: level %q, want warn", c.level)
	}
}

func TestMemberClockLevelEdges(t *testing.T) {
	for _, tc := range []struct {
		previous string
		offset   time.Duration
		want     string
	}{
		{"", 5 * time.Second, memberClockOK},
		{"", 5*time.Second + time.Millisecond, memberClockWarn},
		{memberClockOK, 30*time.Second + time.Millisecond, memberClockClosed},
		{memberClockWarn, 29 * time.Second, memberClockWarn},
		{memberClockClosed, 5*time.Second + time.Millisecond, memberClockClosed},
		{memberClockClosed, -5 * time.Second, memberClockOK},
	} {
		if got := memberClockLevel(tc.previous, tc.offset); got != tc.want {
			t.Errorf("memberClockLevel(%q, %v) = %q, want %q", tc.previous, tc.offset, got, tc.want)
		}
	}
}

// No verdict before 3 samples; then the median of the last 5, so one outlier
// does not close the member and an old sample leaves the window.
func TestMemberClockMedianNeedsMinimumSamples(t *testing.T) {
	c := feedMemberClock(t, nil, 1, 40*time.Second, 40*time.Second)
	if c.level != "" || c.closed() {
		t.Fatalf("2 samples: level %q, want no verdict", c.level)
	}
	c = feedMemberClock(t, c, 1, 40*time.Second)
	if !c.closed() {
		t.Fatalf("3 samples at 40 s: level %q, want closed", c.level)
	}

	// One outlier among five is outvoted.
	c = feedMemberClock(t, nil, 1, time.Second, 2*time.Second, 120*time.Second, time.Second, 2*time.Second)
	if c.closed() || c.offset != 2*time.Second || c.level != memberClockOK {
		t.Fatalf("outlier: level %q offset %v, want ok at 2s", c.level, c.offset)
	}
	if len(c.samples) != memberClockWindow {
		t.Fatalf("window holds %d samples, want %d", len(c.samples), memberClockWindow)
	}
	// The window slides: three more samples push the outlier and the first
	// two out, and three large ones of the last five are a majority.
	c = feedMemberClock(t, c, 1, 50*time.Second, 50*time.Second, 50*time.Second)
	if !c.closed() || c.offset != 50*time.Second {
		t.Fatalf("3 of last 5 at 50 s: level %q offset %v, want closed at 50s", c.level, c.offset)
	}

	// Of four, the lower middle.
	got := medianMemberClockSample([]memberClockSample{{offset: 4}, {offset: 1}, {offset: 3}, {offset: 2}})
	if got.offset != 2 {
		t.Fatalf("median of 1..4 = %v, want 2", got.offset)
	}
}

// A new leader is a new reference: the verdict against the old one is gone.
func TestMemberClockLeaderChangeStartsAgain(t *testing.T) {
	c := feedMemberClock(t, nil, 1, repeatOffset(40*time.Second, 3)...)
	if !c.closed() {
		t.Fatalf("level %q, want closed", c.level)
	}
	c = feedMemberClock(t, c, 2, 40*time.Second)
	if c.closed() || c.level != "" || c.leader != 2 || len(c.samples) != 1 {
		t.Fatalf("after leader change: leader %d level %q samples %d, want leader 2, no verdict, 1 sample", c.leader, c.level, len(c.samples))
	}
}

// Only probes with a round trip under 1 s and a well-formed leader clock are
// samples; the offset is from the midpoint, the uncertainty half the trip.
func TestMemberClockSampleRoundTripGate(t *testing.T) {
	sent := time.UnixMilli(1_800_000_000_000)
	leaderAt := sent.Add(-40 * time.Second) // this member is 40 s fast
	header := strconv.FormatInt(leaderAt.UnixMilli(), 10)

	sample, ok := memberClockSampleOf(sent, sent.Add(200*time.Millisecond), header)
	if !ok {
		t.Fatal("200 ms round trip: no sample")
	}
	if want := 40*time.Second + 100*time.Millisecond; sample.offset != want {
		t.Fatalf("offset %v, want %v", sample.offset, want)
	}
	if sample.uncertainty != 100*time.Millisecond {
		t.Fatalf("uncertainty %v, want 100ms", sample.uncertainty)
	}
	if _, ok := memberClockSampleOf(sent, sent.Add(999*time.Millisecond), header); !ok {
		t.Fatal("999 ms round trip: no sample, want one")
	}
	for name, tc := range map[string]struct {
		received time.Time
		header   string
	}{
		"1 s round trip":     {sent.Add(time.Second), header},
		"3 s round trip":     {sent.Add(3 * time.Second), header},
		"negative trip":      {sent.Add(-time.Millisecond), header},
		"no header":          {sent.Add(time.Millisecond), ""},
		"malformed header":   {sent.Add(time.Millisecond), "12:00"},
		"zero leader clock":  {sent.Add(time.Millisecond), "0"},
		"negative leader ms": {sent.Add(time.Millisecond), "-5"},
	} {
		if sample, ok := memberClockSampleOf(sent, tc.received, tc.header); ok {
			t.Errorf("%s: sample %+v, want none", name, sample)
		}
	}
}
