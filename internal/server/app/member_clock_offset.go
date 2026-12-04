package app

import (
	"slices"
	"strconv"
	"time"
)

// A member that does not lead measures how far its wall clock is from the
// leader's on the probe of its route to the leader, and closes readiness and
// business while the two are too far apart
// (docs/adr/0109-member-serving-state.md, decision 12). Every member compares
// replicated expiry times (sessions, sign-in tickets, tokens, certificates)
// with its own clock; the limit bounds how wrong those comparisons can be.

// memberClockHeader carries the answering member's wall clock, in Unix
// milliseconds, on both answers of the member route's reach probe.
const memberClockHeader = "X-Gpuworks-Member-Time"

const (
	// memberClockWarnAfter is the soft limit: beyond it the member warns and
	// keeps serving. Synchronized hosts agree to milliseconds.
	memberClockWarnAfter = 5 * time.Second
	// memberClockCloseAfter is the hard limit. A sign-in ticket lives
	// accounts.TicketTTL (60 s); it is written by one leader and, after a
	// leader change, compared by the next, so within 30 s a fresh ticket
	// keeps at least half its life. Every other fixed expiry window is
	// larger. Neither limit is stretched by the storage tier: the windows
	// they protect do not grow when storage slows down.
	memberClockCloseAfter = 30 * time.Second
	// memberClockMaxRoundTrip bounds a kept sample's error to half of it,
	// a tenth of the soft limit.
	memberClockMaxRoundTrip = time.Second
	// The verdict is the median of the last memberClockWindow samples and
	// needs memberClockMinSamples of them, so one outlier or a paused VM
	// does not flip it.
	memberClockWindow     = 5
	memberClockMinSamples = 3
)

// Levels of a member's clock against the leader's.
const (
	memberClockOK     = "ok"
	memberClockWarn   = "warn"
	memberClockClosed = "closed"
)

// memberClockSample is one measurement: this member's clock minus the
// leader's (positive when this member is fast), true to within uncertainty.
type memberClockSample struct {
	offset      time.Duration
	uncertainty time.Duration
}

// memberClockSampleOf measures one probe: sent and received are this
// member's clock just before the request and just after the answer's header,
// and header is the answer's memberClockHeader. The leader read its clock
// between the two, so the true offset is within half the round trip of the
// midpoint's. A probe with no or a malformed header, a round trip of
// memberClockMaxRoundTrip or more, or a negative one (the clock was stepped
// during the probe) is no sample.
func memberClockSampleOf(sent, received time.Time, header string) (memberClockSample, bool) {
	if header == "" {
		return memberClockSample{}, false
	}
	leaderMillis, err := strconv.ParseInt(header, 10, 64)
	if err != nil || leaderMillis <= 0 {
		return memberClockSample{}, false
	}
	roundTrip := received.Sub(sent)
	if roundTrip < 0 || roundTrip >= memberClockMaxRoundTrip {
		return memberClockSample{}, false
	}
	midpoint := sent.Add(roundTrip / 2)
	return memberClockSample{
		offset:      midpoint.Sub(time.UnixMilli(leaderMillis)),
		uncertainty: roundTrip / 2,
	}, true
}

// memberClock is the verdict on this member's clock against one leader. A
// value is never changed once published; next returns a new one.
type memberClock struct {
	leader  uint64
	samples []memberClockSample
	// level is empty until memberClockMinSamples samples are in; offset and
	// uncertainty are then the median sample's.
	level       string
	offset      time.Duration
	uncertainty time.Duration
	measuredAt  time.Time
}

// next is the verdict after one more sample against leader, measured at at.
// Samples against another leader do not count: a new leader is a new
// reference, so the verdict starts again from nothing and the member is
// open until it is judged.
func (c *memberClock) next(leader uint64, sample memberClockSample, at time.Time) *memberClock {
	out := &memberClock{leader: leader}
	if c != nil && c.leader == leader {
		out.samples = append(out.samples, c.samples...)
		out.level = c.level
	}
	out.samples = append(out.samples, sample)
	if len(out.samples) > memberClockWindow {
		out.samples = out.samples[len(out.samples)-memberClockWindow:]
	}
	out.measuredAt = at
	if len(out.samples) < memberClockMinSamples {
		out.level = ""
		return out
	}
	median := medianMemberClockSample(out.samples)
	out.offset, out.uncertainty = median.offset, median.uncertainty
	out.level = memberClockLevel(out.level, median.offset)
	return out
}

// closed reports that the member refuses business for its clock.
func (c *memberClock) closed() bool {
	return c != nil && c.level == memberClockClosed
}

// memberClockLevel is the level for offset given the previous level: closed
// beyond the hard limit, and once closed until the offset is back within the
// soft limit, so a clock corrected only part way stays closed.
func memberClockLevel(previous string, offset time.Duration) string {
	magnitude := offset.Abs()
	switch {
	case magnitude > memberClockCloseAfter, previous == memberClockClosed && magnitude > memberClockWarnAfter:
		return memberClockClosed
	case magnitude > memberClockWarnAfter:
		return memberClockWarn
	default:
		return memberClockOK
	}
}

// medianMemberClockSample is the sample with the median offset; of an even
// count, the lower middle one.
func medianMemberClockSample(samples []memberClockSample) memberClockSample {
	sorted := slices.Clone(samples)
	slices.SortFunc(sorted, func(a, b memberClockSample) int {
		switch {
		case a.offset < b.offset:
			return -1
		case a.offset > b.offset:
			return 1
		}
		return 0
	})
	return sorted[(len(sorted)-1)/2]
}
