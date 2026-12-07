//go:build linux && dqlite

package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

// closedMemberWire is a closed member's 503 body on the wire: the product
// error CLUSTER_MEMBER_NOT_READY with its English fallback and no params
// (ADR 0109 decision 15).
const closedMemberWire = `{"code":"CLUSTER_MEMBER_NOT_READY","error":"member business service is not ready"}` + "\n"

// Every answer of a closed member is the coded body, whatever refused and
// whoever asked: business, readiness, a member probe, a refusal an operator
// has to end, and the unmarked answer a forward gives a client that went
// away. The status and headers are the ones the plain-text answer had: the
// refusal code only in the header (none for the gone client), Retry-After
// only for a state that passes by itself, no-store and nosniff; only the
// Content-Type is now JSON.
func TestAClosedMemberAnswersTheCodedNotReadyError(t *testing.T) {
	refuse := func(reason string) func(*businessRefusals, http.ResponseWriter, *http.Request) {
		return func(b *businessRefusals, w http.ResponseWriter, r *http.Request) { b.refuse(w, r, reason) }
	}
	gate := func(b *businessRefusals, w http.ResponseWriter, r *http.Request) {
		g := newBusinessHandlerGate()
		g.refusals = b
		g.ServeHTTP(w, r)
	}
	cases := []struct {
		name    string
		answer  func(*businessRefusals, http.ResponseWriter, *http.Request)
		path    string
		headers map[string]string
		counted bool
	}{
		{"business on a gate without a generation", gate, "/api/v1/nodes", map[string]string{
			"Retry-After": closedRetryAfter, businessRefusalHeader: refusalNoGeneration}, true},
		{"readiness on a gate without a generation", gate, "/api/v1/readyz", map[string]string{
			"Retry-After": closedRetryAfter, businessRefusalHeader: refusalNoGeneration}, false},
		{"a member probe", refuse(refusalNoKnownLeader), memberReachPath, map[string]string{
			"Retry-After": closedRetryAfter, businessRefusalHeader: refusalNoKnownLeader}, false},
		{"a refusal an operator has to end", refuse(refusalMemberRevoked), "/api/v1/nodes", map[string]string{
			businessRefusalHeader: refusalMemberRevoked}, true},
		// The forwarder's error handler answers a client that went away with
		// answerNotReady alone, no mark (member_forward.go): no refusal header.
		{"the unmarked answer, as to a forward whose client went away", func(_ *businessRefusals, w http.ResponseWriter, _ *http.Request) { answerNotReady(w) },
			"/api/v1/nodes", map[string]string{"Retry-After": closedRetryAfter}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := newTestRefusals(time.Hour)
			rec := httptest.NewRecorder()
			tc.answer(b, rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != closedMemberWire {
				t.Fatalf("answered %d %q, want 503 %q", rec.Code, rec.Body.String(), closedMemberWire)
			}
			want := http.Header{}
			for name, value := range map[string]string{"Content-Type": "application/json", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff"} {
				want.Set(name, value)
			}
			for name, value := range tc.headers {
				want.Set(name, value)
			}
			if !reflect.DeepEqual(rec.Header(), want) {
				t.Fatalf("headers %v, want %v", rec.Header(), want)
			}
			// The body names no reason: params are absent, not empty.
			var doc map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || len(doc) != 2 {
				t.Fatalf("body %q has keys other than code and error (%v)", rec.Body.String(), err)
			}
			if counts := b.snapshot(); tc.counted != (len(counts) == 1) {
				t.Fatalf("counts %v, counted %v", counts, tc.counted)
			}
		})
	}
}
