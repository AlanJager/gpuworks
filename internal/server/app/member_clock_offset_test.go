package app

import (
	"testing"
	"time"
)

// feedMemberClock gives the verdict the offsets in order against leader and
// returns the result.
func feedMemberClock(t *testing.T, c *memberClock, leader uint64, offsets ...time.Duration) *memberClock {
	t.Helper()
	at := time.Unix(1_800_000_000, 0).UTC()
	for _, offset := range offsets {
		c = c.next(leader, memberClockSample{offset: offset, uncertainty: 3 * time.Millisecond, measured: true}, at)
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
	if len(c.probes) != memberClockWindow {
		t.Fatalf("window holds %d probes, want %d", len(c.probes), memberClockWindow)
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
	if c.closed() || c.level != "" || c.leader != 2 || len(c.probes) != 1 {
		t.Fatalf("after leader change: leader %d level %q probes %d, want leader 2, no verdict, 1 probe", c.leader, c.level, len(c.probes))
	}
}

// Only probes with a round trip under 1 s and a well-formed leader clock
// (RFC 3339 with nanoseconds, as a diagnostics part carries it) are samples;
// the offset is from the midpoint, the uncertainty half the trip.
func TestMemberClockSampleRoundTripGate(t *testing.T) {
	sent := time.UnixMilli(1_800_000_000_000)
	leaderAt := sent.Add(-40*time.Second + 250*time.Microsecond) // this member is about 40 s fast
	header := leaderAt.UTC().Format(time.RFC3339Nano)

	sample, ok := memberClockSampleOf(sent, sent.Add(200*time.Millisecond), header)
	if !ok || !sample.measured {
		t.Fatal("200 ms round trip: no sample")
	}
	if want := 40*time.Second + 100*time.Millisecond - 250*time.Microsecond; sample.offset != want {
		t.Fatalf("offset %v, want %v (sub-millisecond precision kept)", sample.offset, want)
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
		"1 s round trip":    {sent.Add(time.Second), header},
		"3 s round trip":    {sent.Add(3 * time.Second), header},
		"negative trip":     {sent.Add(-time.Millisecond), header},
		"no header":         {sent.Add(time.Millisecond), ""},
		"unix milliseconds": {sent.Add(time.Millisecond), "1799999960000"},
		"malformed header":  {sent.Add(time.Millisecond), "12:00"},
		"zero leader clock": {sent.Add(time.Millisecond), time.Time{}.Format(time.RFC3339Nano)},
		"no time zone":      {sent.Add(time.Millisecond), "2027-01-15 08:00:00"},
	} {
		if sample, ok := memberClockSampleOf(sent, tc.received, tc.header); ok || sample.measured {
			t.Errorf("%s: sample %+v, want none", name, sample)
		}
	}
}

// Decision 12's window: a probe without a sample still takes its place.
// A closed verdict survives two such probes (three samples of the last five
// remain) and is forgotten on the third, so a skew that is no longer
// measured does not keep the member closed; judging again needs three new
// samples and starts without the old hysteresis.
func TestMemberClockForgetsAVerdictItCannotMeasure(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	c := feedMemberClock(t, nil, 1, repeatOffset(40*time.Second, 3)...)
	measuredAt := c.measuredAt
	miss := memberClockSample{}
	for i := 1; i <= 2; i++ {
		c = c.next(1, miss, at.Add(time.Duration(i)*time.Minute))
		if !c.closed() || c.offset != 40*time.Second {
			t.Fatalf("after %d probes without a sample: level %q offset %v, want closed at 40s", i, c.level, c.offset)
		}
		if !c.measuredAt.Equal(measuredAt) {
			t.Fatalf("a probe without a sample moved measured_at to %v", c.measuredAt)
		}
	}
	c = c.next(1, miss, at.Add(3*time.Minute))
	if c.closed() || c.level != "" || c.offset != 0 {
		t.Fatalf("after 3 probes without a sample: level %q offset %v, want no verdict", c.level, c.offset)
	}
	// Two new samples are not enough: the window holds two of five.
	c = feedMemberClock(t, c, 1, 40*time.Second, 40*time.Second)
	if c.level != "" {
		t.Fatalf("2 new samples after forgetting: level %q, want no verdict", c.level)
	}
	c = feedMemberClock(t, c, 1, 40*time.Second)
	if !c.closed() {
		t.Fatalf("3 new samples at 40 s: level %q, want closed", c.level)
	}
	// Forgotten at 10 s, judged again at 10 s: a warning, not the old
	// closed verdict's hysteresis.
	c = feedMemberClock(t, nil, 1, repeatOffset(40*time.Second, 3)...)
	c = feedMemberClock(t, c, 1, repeatOffset(10*time.Second, 5)...)
	if !c.closed() {
		t.Fatalf("corrected part way: level %q, want closed", c.level)
	}
	for range 3 {
		c = c.next(1, miss, at)
	}
	c = feedMemberClock(t, c, 1, repeatOffset(10*time.Second, 3)...)
	if c.level != memberClockWarn {
		t.Fatalf("10 s judged afresh after forgetting: level %q, want warn", c.level)
	}
}

// Decision 12's two thresholds: a verdict is made on 3 samples among the
// last 5 probes but forgotten only after 3 probes in a row without one.
// Samples that come and go every other probe (round trips around the 1 s
// gate) keep 2 or 3 of the last 5 and never 3 misses in a row, so a clock
// 111 s ahead closes once and stays closed instead of flapping with the
// count.
func TestMemberClockKeepsAVerdictWhileSamplesComeAndGo(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	ahead := memberClockSample{offset: 111 * time.Second, uncertainty: 400 * time.Millisecond, measured: true}
	var c *memberClock
	var levels []string
	changes := 0
	for i := range 12 {
		previous := ""
		if c != nil {
			previous = c.level
		}
		sample := memberClockSample{}
		if i%2 == 0 {
			sample = ahead
		}
		c = c.next(1, sample, at.Add(time.Duration(i)*2*time.Second))
		levels = append(levels, c.level)
		if c.level != previous {
			changes++
		}
	}
	if changes != 1 || !c.closed() || c.offset != 111*time.Second {
		t.Fatalf("levels over 12 alternating probes %q (%d changes), offset %v; want closed once at 111s and kept", levels, changes, c.offset)
	}
	for i, level := range levels[4:] {
		if level != memberClockClosed {
			t.Fatalf("probe %d: level %q after closing, want closed (levels %q)", i+5, level, levels)
		}
	}

	// After a sample, one or two misses in a row keep it; the third
	// forgets it.
	c = c.next(1, ahead, at)
	c = c.next(1, memberClockSample{}, at)
	c = c.next(1, memberClockSample{}, at)
	if !c.closed() {
		t.Fatalf("after 2 probes in a row without a sample: level %q, want closed", c.level)
	}
	c = c.next(1, memberClockSample{}, at)
	if c.level != "" {
		t.Fatalf("after 3 probes in a row without a sample: level %q, want no verdict", c.level)
	}
}
