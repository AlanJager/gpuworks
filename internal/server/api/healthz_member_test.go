package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/version"
)

func memberHealthGet(t *testing.T, r *tokenRig, bearer, encoding string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/healthz", nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if encoding != "" {
		req.Header.Set("Accept-Encoding", encoding)
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	body := rec.Body.Bytes()
	if rec.Header().Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body, err = io.ReadAll(zr); err != nil {
			t.Fatal(err)
		}
	}
	return rec, string(body)
}

// The authenticated /api/v1/healthz of a control-plane member is the server's
// health with the member's answers, built from their values: plain or
// gzipped, the client reads the same document, and no cache keeps it. A
// server that is no member answers the server's health alone, as before.
func TestManagementHealthCarriesTheMemberAnswersInEveryEncoding(t *testing.T) {
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "v9.9.9"
	setEdition(t, "community")
	asked := 0
	r := newTokenRig(t, func(d *Deps) {
		d.Health.SessionCount = func() int { return 2 }
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers {
			asked++
			return dto.MemberAnswers{Live: true, BusinessReady: true, EntryCandidate: true, BusinessRefusals: map[string]uint64{"no_known_leader": 3}}
		}
	})
	want := `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":2,"live":true,"business_ready":true,"schedulable":false,"entry_candidate":true,"business_refusals":{"no_known_leader":3}}` + "\n"
	for _, encoding := range []string{"", "gzip"} {
		rec, body := memberHealthGet(t, r, r.session, encoding)
		if rec.Code != http.StatusOK || body != want {
			t.Fatalf("encoding %q: %d %q, want %q", encoding, rec.Code, body, want)
		}
		if rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("encoding %q: headers %v", encoding, rec.Header())
		}
		if gzipped := rec.Header().Get("Content-Encoding") == "gzip"; gzipped != (encoding == "gzip") {
			t.Fatalf("encoding %q: Content-Encoding %q", encoding, rec.Header().Get("Content-Encoding"))
		}
	}
	if asked != 2 {
		t.Fatalf("member answers read %d times for 2 requests", asked)
	}

	// No refusal yet: the key is absent, every answer is still there.
	r = newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers { return dto.MemberAnswers{Live: true, Schedulable: true} }
	})
	if _, body := memberHealthGet(t, r, r.session, "gzip"); body != `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":0,"live":true,"business_ready":false,"schedulable":true,"entry_candidate":false}`+"\n" {
		t.Fatalf("member without refusals: %q", body)
	}
	// The token check still comes first; the member says nothing to a
	// caller without one.
	if rec, body := memberHealthGet(t, r, "", "gzip"); rec.Code != http.StatusUnauthorized || bytes.Contains([]byte(body), []byte("business_ready")) {
		t.Fatalf("without a token: %d %q", rec.Code, body)
	}
	// The public probe never carries the member's answers.
	pub := httptest.NewRecorder()
	r.h.ServeHTTP(pub, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if pub.Body.String() != `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":0}`+"\n" {
		t.Fatalf("public /healthz: %q", pub.Body.String())
	}

	// A server that is no member: the server's health, as before.
	r = newTokenRig(t)
	rec, body := memberHealthGet(t, r, r.session, "")
	if rec.Code != http.StatusOK || body != `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":0}`+"\n" || rec.Header().Get("Cache-Control") != "" {
		t.Fatalf("single server: %d %q %v", rec.Code, body, rec.Header())
	}
}
