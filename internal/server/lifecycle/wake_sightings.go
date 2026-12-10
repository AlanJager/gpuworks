package lifecycle

import (
	"sync"
	"time"
)

// WakeSightingsKeep is how long a sighting not renewed is kept: as long as
// a sleep's guard looks back in the timeline for a wake's order, so a wake
// the timeline cannot place is still counted from its first sighting
// however seldom a sleep asks about it.
const WakeSightingsKeep = time.Hour

// WakeSightings is when this server first saw each instance's wake in flight
// (ADR 0059 decision 8). A sleep's guard counts the time a wake has had to
// land from its order, read from the timeline; the timeline may not say (a
// row from before the order and its entry were written together, an order
// older than the guard looks back), and missing evidence must never read as
// the limit having passed, so a wake it cannot place is counted from this
// first sighting instead. Each server sees for itself, so a server that took
// over holds such an instance back again before letting a sleep through.
//
// A sighting is dropped once the instance is seen with no wake in flight
// (Landed), and one not renewed within forgetAfter starts again: in so long
// a gap the wake may have landed unseen and another begun. Its zero value
// forgets nothing; New sets forgetAfter (WakeSightingsKeep for the server's).
type WakeSightings struct {
	mu          sync.Mutex
	forgetAfter time.Duration
	seen        map[string]sighting
	// swept is when stale sightings were last dropped: at most once per
	// forgetAfter, so a look at many waking instances does not walk the
	// memory once per instance.
	swept time.Time
}

type sighting struct{ first, last time.Time }

// NewWakeSightings is a WakeSightings that starts a sighting again when it
// was not renewed within forgetAfter.
func NewWakeSightings(forgetAfter time.Duration) *WakeSightings {
	return &WakeSightings{forgetAfter: forgetAfter}
}

// Sighted notes that the instance's wake is in flight at now and returns
// when this server first saw it so. Sightings not renewed within
// forgetAfter are dropped (swept at most once per forgetAfter), so the
// memory holds only instances seen waking lately.
func (s *WakeSightings) Sighted(uuid string, now time.Time) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.forgetAfter > 0 && now.Sub(s.swept) > s.forgetAfter {
		s.swept = now
		for id, seen := range s.seen {
			if now.Sub(seen.last) > s.forgetAfter {
				delete(s.seen, id)
			}
		}
	}
	seen, ok := s.seen[uuid]
	if ok && s.forgetAfter > 0 && now.Sub(seen.last) > s.forgetAfter {
		ok = false // not renewed in time: the wake may have landed and another begun
	}
	if !ok || now.Before(seen.first) {
		seen.first = now
	}
	if now.After(seen.last) {
		seen.last = now
	}
	if s.seen == nil {
		s.seen = map[string]sighting{}
	}
	s.seen[uuid] = seen
	return seen.first
}

// Landed forgets the instance: it was seen with no wake in flight.
func (s *WakeSightings) Landed(uuid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.seen, uuid)
}
