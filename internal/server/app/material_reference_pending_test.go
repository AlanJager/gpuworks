//go:build linux && dqlite

package app

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// Pending references are reported when they first appear, then at most once
// per materialPendingReportEvery while they last, with a count and one path.
func TestMaterialReferencesPendingIsReportedThrottled(t *testing.T) {
	var out bytes.Buffer
	a := &App{log: slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo}))}
	base := time.Now()
	lines := func() int { return strings.Count(out.String(), "cluster material references are pending replication") }

	a.materialReferencesPendingObserved(base, nil)
	if out.Len() != 0 {
		t.Fatalf("nothing pending was reported: %s", out.String())
	}
	a.materialReferencesPendingObserved(base, []string{"model-logos/b.jpg", "model-logos/a.png"})
	if lines() != 1 || !strings.Contains(out.String(), "level=WARN") || !strings.Contains(out.String(), "pending=2") || !strings.Contains(out.String(), "example=model-logos/a.png") {
		t.Fatalf("first pending pass was not reported with count and example: %s", out.String())
	}
	a.materialReferencesPendingObserved(base.Add(materialPendingReportEvery-time.Second), []string{"model-logos/a.png"})
	if lines() != 1 {
		t.Fatalf("pending was reported again within the period: %s", out.String())
	}
	a.materialReferencesPendingObserved(base.Add(materialPendingReportEvery), []string{"model-logos/a.png"})
	if lines() != 2 || !strings.Contains(out.String(), "pending_for=5m0s") {
		t.Fatalf("lasting pending was not reported after the period: %s", out.String())
	}
	a.materialReferencesPendingObserved(base.Add(materialPendingReportEvery+time.Minute), nil)
	if !strings.Contains(out.String(), "cluster material references are no longer pending") {
		t.Fatalf("the end of a reported pending run was not reported: %s", out.String())
	}
	out.Reset()
	a.materialReferencesPendingObserved(base.Add(materialPendingReportEvery+2*time.Minute), []string{"model-logos/c.png"})
	if lines() != 1 || !strings.Contains(out.String(), "pending_for=0s") {
		t.Fatalf("a new pending run was not reported at once: %s", out.String())
	}
}
