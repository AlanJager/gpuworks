//go:build linux && dqlite

package app

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestGenerationRequestsDrainIsIdempotentAndCloses pins the drain's state
// machine (GWKS-801 review): admission closes once the drain starts, the
// idle signal fires exactly once however many requests leave or drain is
// called again, and a request that arrives after the drain is refused rather
// than admitted (a second close used to panic).
func TestGenerationRequestsDrainIsIdempotentAndCloses(t *testing.T) {
	t.Run("drain with nothing admitted closes at once and refuses later admissions", func(t *testing.T) {
		q := newGenerationRequests(nil)
		q.drain(time.Hour)
		q.drain(time.Hour)
		q.drain(0)
		if q.enter() {
			t.Fatal("a request admitted after the drain started")
		}
		select {
		case <-q.idle:
		default:
			t.Fatal("nothing was admitted, but the drain did not see the generation idle")
		}
	})

	t.Run("requests that leave after the drain starts close the drain once", func(t *testing.T) {
		q := newGenerationRequests(nil)
		if !q.enter() || !q.enter() {
			t.Fatal("requests before the drain were refused")
		}
		q.drain(time.Hour)
		q.leave()
		select {
		case <-q.idle:
			t.Fatal("idle announced while a request is still admitted")
		default:
		}
		q.leave()
		select {
		case <-q.idle:
		default:
			t.Fatal("the last admitted request left but the drain did not see idle")
		}
		// A later admission is refused; leaving it again would not reclose.
		if q.enter() {
			t.Fatal("a request admitted after the drain")
		}
	})

	t.Run("a refused request gets the generation's answer, not the handler", func(t *testing.T) {
		q := newGenerationRequests(nil)
		q.drain(0)
		reached := false
		h := q.handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil))
		if reached {
			t.Fatal("a request after the drain reached the business handler")
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status %d, want the coded 503", rec.Code)
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Fatal("the refusal carries no Retry-After")
		}
	})

	t.Run("a cut refusal keeps the headers set before the handler ran", func(t *testing.T) {
		q := newGenerationRequests(nil)
		h := q.handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Handler", "dropped")
			q.cutNow()
			<-r.Context().Done()
		}))
		rec := httptest.NewRecorder()
		rec.Header().Set("X-Outer", "kept")
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil))
		if got := rec.Header().Get("X-Outer"); got != "kept" {
			t.Fatalf("the refusal dropped the outer header: %q", got)
		}
		if got := rec.Header().Get("X-Handler"); got != "" {
			t.Fatalf("the refusal kept the handler's header: %q", got)
		}
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("status %d with Retry-After %q, want the coded 503", rec.Code, rec.Header().Get("Retry-After"))
		}
	})
}
