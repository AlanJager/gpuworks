package store

import "context"

// AuditRecordsAsTenant is rows, events of t's tenant, as a reader of the
// tenant who is not a platform administrator sees them (ADR 0104 decision
// 7, amended 2026-12-10). An event whose acting user is not an account of
// the tenant, which only a platform administrator acting on the tenant's
// resources can be, names its actor only as a platform administrator: no
// user id or name, no address it came from, no credential it used. The rows
// are stored whole and stay so: a platform administrator's reads, the
// export of the chain and its verification see every column. Every user
// stays in the tenant it was made in and none is deleted, so whose account
// an actor is reads the same at any time. One read of the tenant's
// accounts by primary key, of at most the distinct actors in rows.
func (t *TenantStore) AuditRecordsAsTenant(ctx context.Context, rows []AuditEvent) ([]AuditRecord, error) {
	var actors []uint
	for _, ev := range rows {
		if ev.ActorUserID != nil {
			actors = append(actors, *ev.ActorUserID)
		}
	}
	own := map[uint]bool{}
	if actors = sortedUnique(actors); len(actors) > 0 {
		var ids []uint
		if err := t.users(t.reader().WithContext(ctx)).Where("id IN ?", actors).Pluck("id", &ids).Error; err != nil {
			return nil, err
		}
		for _, id := range ids {
			own[id] = true
		}
	}
	out := make([]AuditRecord, 0, len(rows))
	for _, ev := range rows {
		rec := ev.Record()
		if ev.ActorUserID != nil && !own[*ev.ActorUserID] {
			rec.ActorUserID, rec.ActorName, rec.ClientAddr, rec.CredentialRef = nil, "", nil, nil
			rec.ActorPlatformAdministrator = true
		}
		out = append(out, rec)
	}
	return out, nil
}

// AuditEventsAsTenant is AuditEvents as a reader of the tenant who is not a
// platform administrator reads it: the records as AuditRecordsAsTenant names
// them, and a filter by an actor that is not an account of the tenant
// matches nothing, so the filter cannot tell which platform administrator
// caused an event the records name only as such (ADR 0104 decision 7,
// amended 2026-12-10). A filter by actor costs one more read by primary key.
func (t *TenantStore) AuditEventsAsTenant(ctx context.Context, f AuditFilter, cursor string, limit int) ([]AuditRecord, string, error) {
	if f.ActorUserID != 0 {
		if _, err := t.s.openAuditCursor(cursor, t.id); err != nil {
			return nil, "", err
		}
		var n int64
		if err := t.users(t.reader().WithContext(ctx)).Where("id = ?", f.ActorUserID).Count(&n).Error; err != nil {
			return nil, "", err
		}
		if n == 0 {
			return []AuditRecord{}, "", nil
		}
	}
	page, err := t.AuditEvents(ctx, f, cursor, limit)
	if err != nil {
		return nil, "", err
	}
	out, err := t.AuditRecordsAsTenant(ctx, page.Events)
	return out, page.Next, err
}
