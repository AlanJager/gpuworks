package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// retentionAudit is an administrator's write of the data retention through
// the API.
var retentionAudit = store.Audit{Tenant: store.DefaultTenantID, ActorKind: store.AuditActorSession, ActorUserID: 1, ActorName: "admin", Action: "settings.manage", RequestID: "rretention-1"}

func retentionEvents(t *testing.T, st *store.Store) []store.AuditEvent {
	t.Helper()
	page, err := st.InTenant(store.DefaultTenantID).AuditEvents(context.Background(), store.AuditFilter{ObjectKind: store.AuditObjectSetting, ObjectID: string(store.SettingDataRetention)}, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	return page.Events
}

// An administrator's retention write through the API commits the setting
// and its audit event together and puts the setting in effect; one the
// setting refuses records nothing and changes nothing; a write with no
// caller (the configuration's) records nothing.
//
// go test -tags tenantguard -run TestRetentionWriteThroughTheAPIRecordsItsEvent ./internal/server/app/
func TestRetentionWriteThroughTheAPIRecordsItsEvent(t *testing.T) {
	now := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)
	ops, st, _ := newTestOpsStats(t, &now)
	api := &analyticsAPI{ops: ops, store: st}

	if err := ops.SetRetention(ops.Retention()); err != nil {
		t.Fatal(err)
	}
	if got := retentionEvents(t, st); len(got) != 0 {
		t.Fatalf("a write with no caller recorded %d events", len(got))
	}

	in := retentionDTO(ops.Retention())
	in.AuditDays = 200
	view, err := api.SetRetention(retentionAudit, in)
	if err != nil {
		t.Fatal(err)
	}
	if view.Value.AuditDays != 200 || ops.Retention().AuditDays != 200 {
		t.Fatalf("in effect after the write: view %d, ops %d", view.Value.AuditDays, ops.Retention().AuditDays)
	}
	got := retentionEvents(t, st)
	if len(got) != 1 {
		t.Fatalf("events after the write = %d, want 1", len(got))
	}
	if e := got[0]; e.Action != "settings.manage" || e.RequestID == nil || *e.RequestID != "rretention-1" || e.ActorUserID == nil || *e.ActorUserID != 1 || e.Result != store.AuditResultOK {
		t.Fatalf("event = %+v", e)
	}

	before := ops.Retention()
	bad := in
	bad.UsageHourlyDays = 1
	var invalid *store.DataRetentionError
	if _, err := api.SetRetention(retentionAudit, bad); !errors.As(err, &invalid) || invalid.Field != "usage_hourly_days" {
		t.Fatalf("refused write = %v", err)
	}
	if ops.Retention() != before {
		t.Fatalf("a refused write changed the setting: %+v", ops.Retention())
	}
	if got := retentionEvents(t, st); len(got) != 1 {
		t.Fatalf("events after a refused write = %d, want 1", len(got))
	}
}
