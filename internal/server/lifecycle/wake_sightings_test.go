package lifecycle

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// A sighting is the server's memory of one wake: one seen with no wake in
// flight is forgotten, and one not renewed for the limit starts again, since
// the wake may have landed and another begun in the gap.
func TestASightingStartsAgainAfterALandingOrAGap(t *testing.T) {
	seen := NewWakeSightings(proto.SleepOrderTimeout)
	t0 := time.Now()
	if got := seen.Sighted("a", t0); !got.Equal(t0) {
		t.Fatalf("first sighting %v", got)
	}
	if got := seen.Sighted("a", t0.Add(5*time.Minute)); !got.Equal(t0) {
		t.Fatalf("renewed sighting %v, want the first %v", got, t0)
	}
	seen.Landed("a")
	if got := seen.Sighted("a", t0.Add(6*time.Minute)); !got.Equal(t0.Add(6 * time.Minute)) {
		t.Fatalf("after landing %v, want a new first sighting", got)
	}
	gap := t0.Add(6*time.Minute + proto.SleepOrderTimeout + time.Second)
	if got := seen.Sighted("a", gap); !got.Equal(gap) {
		t.Fatalf("after a gap %v, want a new first sighting", got)
	}
}

// A server's sightings live in its Orders, one memory for every sleep order.
func TestOrdersShareOneWakeSightings(t *testing.T) {
	var o Orders
	t0 := time.Now()
	o.Sightings().Sighted("a", t0)
	if got := o.Sightings().Sighted("a", t0.Add(time.Minute)); !got.Equal(t0) {
		t.Fatalf("second look through Orders %v, want the first sighting %v", got, t0)
	}
}
