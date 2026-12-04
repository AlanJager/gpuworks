//go:build linux && dqlite

package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
)

// A member cut off from both peers has no leader, so readyz's business read
// cannot complete. Three real voters: the two others stop, and the member
// that remains still holds a valid proof. Its readyz must answer inside the
// entry's check timeout (2 s on the standard tier, the fixture's), with a
// refusal code the entry can log, not after the read's own 5 s bound with
// an uncoded 503.
func TestNativeReadyzOfACutOffMemberAnswersWithinTheCheck(t *testing.T) {
	const checkTimeout = 2 * time.Second
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	leader, err := f.databases[0].Leader(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The member that remains is a follower, as a member cut off from the
	// leader and the other follower is.
	cut := -1
	for i, database := range f.databases {
		if database.ID != leader.ID {
			cut = i
			break
		}
	}
	st := f.stores[cut]
	if err := st.CheckBusinessReads(ctx); err != nil {
		t.Fatalf("the member reads before the cut: %v", err)
	}
	signer, err := auth.NewTokenSigner("private-cut-off-readiness", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	e := newMaterialEligibility(time.Now, func(context.Context) (bool, error) { return true, nil }, materialReproofInterval)
	gate := newBusinessHandlerGate()
	gate.requireMaterialEligibility()
	gate.setMaterialEligibility(e)
	gate.setBusinessHandler(memberServiceHandler(api.Router(api.Deps{Store: st, AuthSigner: signer}), &App{store: st, memberState: memberState{materialEligibility: e}}, nil))
	readyz := func() (*httptest.ResponseRecorder, time.Duration) {
		rec := httptest.NewRecorder()
		started := time.Now()
		gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil).WithContext(ctx))
		return rec, time.Since(started)
	}
	if ready, err := e.Reprove(ctx); !ready || err != nil {
		t.Fatal(ready, err)
	}
	if rec, _ := readyz(); rec.Code != http.StatusOK {
		t.Fatalf("readyz before the cut: %d %q", rec.Code, rec.Header().Get(businessRefusalHeader))
	}

	for i, database := range f.databases {
		if i != cut {
			if err := database.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Wait until the member's read really cannot reach a leader.
	for deadline := time.Now().Add(time.Minute); ; {
		probe, stop := context.WithTimeout(ctx, 500*time.Millisecond)
		err := st.CheckBusinessReads(probe)
		stop()
		if err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the cut-off member still reads through a leader")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// The proof itself is fresh: readiness is decided by the read alone.
	if ready, err := e.Reprove(ctx); !ready || err != nil {
		t.Fatal(ready, err)
	}
	for attempt := range 3 {
		rec, took := readyz()
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(businessRefusalHeader) != refusalRequestDeadline || took >= checkTimeout {
			t.Fatalf("readyz %d on the cut-off member: %d %q after %s, want 503 %q within %s",
				attempt, rec.Code, rec.Header().Get(businessRefusalHeader), took, refusalRequestDeadline, checkTimeout)
		}
	}
}
