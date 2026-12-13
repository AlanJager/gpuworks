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
