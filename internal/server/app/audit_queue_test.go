package app

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/tsdb"
)

// The drops are sent as cumulative gpuworks_audit_dropped_total samples, one
// per reason, only when a count grew.
func TestAuditDropReporterSendsGrownCounts(t *testing.T) {
	var got [][]tsdb.Sample
	at := time.UnixMilli(1_000)
	report := auditDropReporter(func(s []tsdb.Sample) { got = append(got, s) }, func() time.Time { return at })
	report(map[string]uint64{})
	report(map[string]uint64{"rate_limited": 3})
	report(map[string]uint64{"rate_limited": 3})
	report(map[string]uint64{"rate_limited": 3, "queue_full": 1})
	if len(got) != 2 {
		t.Fatalf("%d sends, want 2", len(got))
	}
	if s := got[0]; len(s) != 1 || s[0].Metric != metricAuditDroppedTotal || s[0].Labels["reason"] != "rate_limited" || s[0].Value != 3 || s[0].TimeMS != 1_000 {
		t.Fatalf("first send %+v", s)
	}
	if s := got[1]; len(s) != 1 || s[0].Labels["reason"] != "queue_full" || s[0].Value != 1 {
		t.Fatalf("second send %+v", s)
	}
	auditDropReporter(nil, time.Now)(map[string]uint64{"queue_full": 1})
}
