package pushstate

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store/pstate"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// A commit of pushed state that a stopping member gave up is what a stop
// without a majority is expected to do (ADR 0112 decision 9): it is logged
// as a warning, not as an error. Any other failed commit stays an error.
// Either way the push is refused and what the tick carried is written by the
// next commit that succeeds.
func TestACommitGivenUpByTheStopIsNotLoggedAsAnError(t *testing.T) {
	for _, c := range []struct {
		name      string
		err       error
		wantLevel string
	}{
		{"given up by the stop", fmt.Errorf("%w: no database leader before the stop deadline", pstate.ErrMemberStopping), "WARN"},
		{"any other failure", errors.New("disk I/O error"), "ERROR"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var logged bytes.Buffer
			st := openStore(t, "")
			h := newHarness(t, st, newFakeClock("2026-12-01T00:00:00Z"), func(cfg *Config) {
				cfg.Log = slog.New(slog.NewTextHandler(&logged, nil))
			}).load().run()

			st.failWith.Store(&c.err)
			st.failWrites.Store(1)
			if _, w := h.try(pusherOf(acmeAuthority), extapi.KindAvailability, 1, backupFull); w == nil {
				t.Fatal("a push whose commit failed was acknowledged")
			}
			lines := logged.String()
			if got := strings.Count(lines, "level="+c.wantLevel); got != 1 {
				t.Fatalf("%d %s records, want 1:\n%s", got, c.wantLevel, lines)
			}
			if c.wantLevel == "WARN" && strings.Contains(lines, "level=ERROR") {
				t.Fatalf("a commit the stop gave up was logged as an error:\n%s", lines)
			}
			// Nothing of the failed tick is lost to the next commit.
			h.push(pusherOf(acmeAuthority), extapi.KindAvailability, 1, backupFull)
		})
	}
}
