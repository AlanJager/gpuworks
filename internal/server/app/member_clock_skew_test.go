//go:build linux && dqlite

package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// clockSkewedForward is a member that does not lead (leader 2) whose clock
// verdict is closed at 40 s.
func clockSkewedForward(t *testing.T) *memberForward {
	t.Helper()
	f := routedForward(t, 2, closedPort(t))
	f.clock.Store(feedMemberClock(t, nil, 2, repeatOffset(40*time.Second, 3)...))
	return f
}

// assertClockSkewRefusal checks the coded 503 a closed clock verdict answers
// with: refusal code, Retry-After, no-store and the product error body.
func assertClockSkewRefusal(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503 (body %q)", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(proto.RefusalHeader); got != refusalClockSkew {
		t.Fatalf("refusal %q, want %q", got, refusalClockSkew)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After %q, want 2", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control %q, want no-store", got)
	}
	var body struct {
		Code   string           `json:"code"`
		Error  string           `json:"error"`
		Params map[string]int64 `json:"params"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	if body.Code != "CLOCK_SKEW" || body.Error == "" {
		t.Fatalf("body %q, want code CLOCK_SKEW with an error text", rec.Body.String())
	}
	if body.Params["offset_ms"] != 40000 || body.Params["limit_ms"] != 30000 || len(body.Params) != 2 {
		t.Fatalf("params %v, want offset_ms 40000 and limit_ms 30000", body.Params)
	}
}

// Decision 12: a member whose clock is judged beyond 30 s is not ready and
// refuses business and agent connects with 503 CLOCK_SKEW; once the median
// is back within 5 s it is ready again.
func TestClockSkewClosesReadinessAndBusinessWithCode(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	f := clockSkewedForward(t)
	handler := f.wrap(ok)
	for _, path := range []string{"/api/v1/readyz", "/api/v1/nodes", agentConnectPath + "?lane=ctrl"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		assertClockSkewRefusal(t, rec)
	}
	// Liveness is not about the clock.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz while the clock is off = %d, want 200", rec.Code)
	}
	if answer := f.clockAnswer(); answer == nil || answer.State != memberClockClosed || answer.OffsetMS != 40000 || answer.Leader != 2 {
		t.Fatalf("clock answer %+v, want closed at 40000 ms against leader 2", answer)
	}

	// Corrected to 10 s: still closed. Within 5 s: ready.
	for range 5 {
		f.noteMemberClock(2, memberClockSample{offset: 10 * time.Second}, true)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(proto.RefusalHeader) != refusalClockSkew {
		t.Fatalf("readyz at 10 s after closing = %d %q, want 503 clock_skew", rec.Code, rec.Header().Get(proto.RefusalHeader))
	}
	for range 3 {
		f.noteMemberClock(2, memberClockSample{offset: 4 * time.Second}, true)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("readyz at 4 s = %d %q, want 200", rec.Code, rec.Header().Get(proto.RefusalHeader))
	}
}

// The leader is the reference: it never refuses for its own clock and
// reports no offset; a verdict left from before it led is dropped.
func TestClockSkewLeaderNeverRefuses(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	f := routedForward(t, 1, "")
	f.clock.Store(feedMemberClock(t, nil, 2, repeatOffset(40*time.Second, 3)...))
	rec := httptest.NewRecorder()
	f.wrap(ok).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("leader readyz = %d %q, want 200", rec.Code, rec.Header().Get(proto.RefusalHeader))
	}
	if answer := f.clockAnswer(); answer != nil {
		t.Fatalf("leader clock answer %+v, want none", answer)
	}
	f.forgetMemberClock()
	if f.clock.Load() != nil {
		t.Fatal("verdict kept after this member leads")
	}
}

// A probe without a sample keeps the verdict against the same leader and
// drops one against another.
func TestClockSkewVerdictDroppedWithItsReference(t *testing.T) {
	f := clockSkewedForward(t)
	f.noteMemberClock(2, memberClockSample{}, false)
	if !f.clock.Load().closed() {
		t.Fatal("an unsampled probe of the same leader dropped the verdict")
	}
	f.noteMemberClock(3, memberClockSample{}, false)
	if f.clock.Load() != nil {
		t.Fatal("verdict against leader 2 kept after leader 3 was probed")
	}
}

// The leader's reach answer carries its wall clock in Unix milliseconds,
// on the 204 and on the 503 not_the_leader alike.
func TestClockSkewReachAnswerCarriesTheClock(t *testing.T) {
	at := time.UnixMilli(1_800_000_123_456)
	for _, leader := range []uint64{1, 2} {
		f := routedForward(t, leader, "")
		f.now = func() time.Time { return at }
		r := httptest.NewRequest(http.MethodGet, memberReachPath, nil)
		r = r.WithContext(withMemberCall(r.Context(), memberCallOwn))
		w := httptest.NewRecorder()
		f.serveReach(w, r)
		if got := w.Header().Get(memberClockHeader); got != "1800000123456" {
			t.Fatalf("leader %d: answer %d with clock %q, want 1800000123456", leader, w.Code, got)
		}
	}
}

// Through the real member route: a follower whose clock runs 40 s ahead of
// the leader's closes readiness with clock_skew after three probes and is
// ready again once its clock is corrected.
func TestClockSkewFollowerReadinessFollowsItsClock(t *testing.T) {
	var ahead atomic.Int64 // milliseconds member 2's clock is ahead
	ahead.Store(40_000)
	c := newForwardClusterWith(t, func(m *forwardMember) {
		if m.id == 2 {
			m.forward.now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load()) * time.Millisecond) }
		}
	}, 1, 2)
	c.lead(1)
	follower := c.members[2]
	waitReadyz(t, follower, http.StatusServiceUnavailable, refusalClockSkew, 20*time.Second)
	if answer := follower.forward.clockAnswer(); answer == nil || answer.State != memberClockClosed ||
		answer.OffsetMS < 39_000 || answer.OffsetMS > 41_000 || answer.Leader != 1 {
		t.Fatalf("follower clock answer %+v, want closed near 40000 ms against leader 1", answer)
	}
	if got := c.members[1].forward.clockAnswer(); got != nil {
		t.Fatalf("leader clock answer %+v, want none", got)
	}
	waitReadyz(t, c.members[1], http.StatusOK, "", 5*time.Second)
	ahead.Store(0)
	waitReadyz(t, follower, http.StatusOK, "", 30*time.Second)
	if answer := follower.forward.clockAnswer(); answer == nil || answer.State != memberClockOK {
		t.Fatalf("follower clock answer after correction %+v, want ok", answer)
	}
}
