package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Two PD updates whose reads come before either write (ADR 0131 decision
// 3): the first shrinks prefill to one unit; the second, judged against the
// earlier read of two units, does not grow by that read but would grow what
// is stored now. Its write is refused with store.ErrStateChanged and the
// first one's placement stays.
//
//	go test ./internal/server/api -run '^TestAPDUpdateJudgedOnAnEarlierReadIsNotWritten$' -count=1 -v
func TestAPDUpdateJudgedOnAnEarlierReadIsNotWritten(t *testing.T) {
	h, st, created := createPDForOps(t)
	earlier := mustDeployment(t, st, created.ID)
	placement, err := planning.ParsePlacement(earlier.Placement)
	if err != nil || placement.PD == nil || len(placement.PD.Units("prefill")) != 2 {
		t.Fatalf("placement = %s, %v; want two prefill units", earlier.Placement, err)
	}
	var two map[string]planning.PDRole
	if err := json.Unmarshal([]byte(`{"prefill":{"units":[{"node_uuid":"pd-a","gpus":[0]},{"node_uuid":"pd-a","gpus":[1]}]}}`), &two); err != nil {
		t.Fatal(err)
	}
	if planning.PDUpdateGrows(placement.PD, two) {
		t.Fatal("the second update grows by the earlier read; the case needs one that does not")
	}

	if rec := pdOpsRequest(h.updatePD, http.MethodPut, created.ID, `{"roles":{"prefill":{"units":[{"node_uuid":"pd-a","gpus":[0]}]}}}`); rec.Code != http.StatusOK {
		t.Fatalf("shrink = %d %s", rec.Code, rec.Body)
	}
	shrunk := mustDeployment(t, st, created.ID).Placement

	if _, err := h.scaling().ApplyPDUpdate(earlier, placement.PD, planning.PDUpdate{Roles: two}); !errors.Is(err, store.ErrStateChanged) {
		t.Fatalf("update over the earlier read = %v, want store.ErrStateChanged", err)
	}
	if got := mustDeployment(t, st, created.ID).Placement; got != shrunk {
		t.Fatalf("placement = %s, want the shrink's %s", got, shrunk)
	}
}

// A PD update that was not written is answered on the wire: a placement
// another write changed meanwhile is 409 REPLICAS_CHANGED, to be read again
// and retried; a deployment deleted meanwhile is 404; a scaling refusal
// keeps its own status, and any other failure is 500.
func TestAPDUpdateThatWasNotWrittenOnTheWire(t *testing.T) {
	invalid := messages.NewProductError(messages.ErrorPDImmutable, "the mode cannot change", nil)
	for _, tc := range []struct {
		name   string
		err    error
		status int
		wire   string
	}{
		{"changed meanwhile", fmt.Errorf("set placement: %w", store.ErrStateChanged), http.StatusConflict,
			`{"code":"REPLICAS_CHANGED","error":"the replicas changed since the request was read; read them again"}`},
		{"deleted meanwhile", store.ErrNotFound, http.StatusNotFound, noRowWire},
		{"a scaling refusal", &planning.ScaleError{Kind: planning.ScaleInvalid, Err: invalid}, http.StatusBadRequest,
			`{"code":"PD_IMMUTABLE","error":"the mode cannot change"}`},
		{"the server's own", errors.New("disk on fire"), http.StatusInternalServerError, ""},
	} {
		rec := httptest.NewRecorder()
		writePDUpdateErr(rec, tc.err)
		if rec.Code != tc.status {
			t.Fatalf("%s: status = %d %s, want %d", tc.name, rec.Code, rec.Body, tc.status)
		}
		if got := strings.TrimSpace(rec.Body.String()); tc.wire != "" && got != tc.wire {
			t.Fatalf("%s: body = %s, want %s", tc.name, got, tc.wire)
		}
	}
}
