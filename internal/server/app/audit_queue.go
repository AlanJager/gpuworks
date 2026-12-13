package app

import (
	"context"
	"sort"
	"time"

	"gpuworks.ai/gpuworks/internal/server/tsdb"
)

// metricAuditDroppedTotal counts the best-effort audit events (refusals,
// failures and route-level events of write requests) this member dropped,
// by reason: queue_full, rate_limited, write_failed or invalid (ADR 0104
// decision 3).
const metricAuditDroppedTotal = "gpuworks_audit_dropped_total"

// runAuditQueue appends the audit events this member's requests queued, and
// records the drops as cumulative samples whenever they change.
func (a *App) runAuditQueue(ctx context.Context) {
	var sink func([]tsdb.Sample)
	if a.obs != nil {
		sink = proxyMetricsSink(a.obs)
	}
	a.store.RunAuditQueue(ctx, auditDropReporter(sink, time.Now))
}

// auditDropReporter turns the drop counts into gpuworks_audit_dropped_total
// samples, one per reason, sent only when a count grew.
func auditDropReporter(sink func([]tsdb.Sample), now func() time.Time) func(map[string]uint64) {
	sent := map[string]uint64{}
	return func(dropped map[string]uint64) {
		if sink == nil {
			return
		}
		reasons := make([]string, 0, len(dropped))
		for reason, n := range dropped {
			if n > sent[reason] {
				reasons = append(reasons, reason)
			}
		}
		if len(reasons) == 0 {
			return
		}
		sort.Strings(reasons)
		samples := make([]tsdb.Sample, 0, len(reasons))
		for _, reason := range reasons {
			samples = append(samples, tsdb.Sample{Metric: metricAuditDroppedTotal,
				Labels: map[string]string{"node": "server", "reason": reason}, Value: float64(dropped[reason]), TimeMS: now().UnixMilli()})
			sent[reason] = dropped[reason]
		}
		sink(samples)
	}
}
