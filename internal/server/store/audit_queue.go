package store

import (
	"context"
	"sync"
	"time"

	"gorm.io/gorm"
)

// The refusals and failures of write requests (ADR 0104 decision 3) happen
// before any write or after one rolled back: there is no transaction to share.
// They are recorded best effort: the request only puts its event on a bounded
// in-process queue, without I/O, and a loop appends what is queued at most
// once a second, a batch in one transaction, to the same chain. A full queue
// or an actor over its rate drops the event and counts it by reason
// (gpuworks_audit_dropped_total{reason}); what is queued when the process
// ends is lost. Successful writes never go through here: they are appended
// in their own transaction.

// The reasons a queued event was dropped.
const (
	AuditDropQueueFull   = "queue_full"
	AuditDropRateLimited = "rate_limited"
	AuditDropWriteFailed = "write_failed"
	// AuditDropInvalid: the event lacked what every event needs (an actor,
	// an action, a tenant); a programming error, counted rather than
	// silently lost.
	AuditDropInvalid = "invalid"
)

// auditQueueCapacity is how many events wait for the next batch at most;
// auditQueueBatch how many one transaction appends.
const (
	auditQueueCapacity = 4096
	auditQueueBatch    = 500
)

// auditActorRate and auditActorBurst bound one actor's queued refusals and
// failures: a script hitting a refusal in a loop fills its own bucket, not
// the queue. An actor's route-level ok events, each after a write that
// happened, have a bucket of their own ten times as large, so a busy
// script's successes are kept while one actor alone still cannot fill the
// queue that holds everyone's refusals.
const (
	auditActorRate  = 5.0 // events per second
	auditActorBurst = 20.0
	auditOKFactor   = 10.0
)

// auditQueue is the Store's queue of best-effort events.
type auditQueue struct {
	mu      sync.Mutex
	rows    []*AuditEvent
	buckets map[string]*auditBucket
	dropped map[string]uint64
	wake    chan struct{}
}

type auditBucket struct {
	tokens float64
	at     time.Time
	// scale multiplies the rate and the burst (auditOKFactor for ok
	// events).
	scale float64
}

func (q *auditQueue) init() {
	if q.buckets == nil {
		q.buckets = map[string]*auditBucket{}
		q.dropped = map[string]uint64{}
		q.wake = make(chan struct{}, 1)
	}
}

// allow takes one token of actor's bucket at now; scale sizes a new bucket.
func (q *auditQueue) allow(actor string, scale float64, now time.Time) bool {
	b := q.buckets[actor]
	if b == nil {
		b = &auditBucket{tokens: auditActorBurst * scale, at: now, scale: scale}
		q.buckets[actor] = b
	}
	b.tokens = min(auditActorBurst*b.scale, b.tokens+now.Sub(b.at).Seconds()*auditActorRate*b.scale)
	b.at = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// QueueAudit puts the refused or failed event of a with code on obj, or a
// route-level ok event, on the queue for the next batch (ADR 0104 decision
// 3). It never blocks and does no I/O: an event over the queue's capacity,
// or a refusal or failure over its actor's rate, is dropped and counted. The
// event keeps the time it was queued.
func (s *Store) QueueAudit(a Audit, obj AuditObject, result, code string) {
	row := a.rowAt(time.Now().UTC(), obj, result, code)
	invalid := validAuditRow(row) != nil
	key, scale := auditActorKey(a), 1.0
	if result == AuditResultOK {
		key, scale = "ok\x00"+key, auditOKFactor
	}
	q := &s.auditQueue
	q.mu.Lock()
	defer q.mu.Unlock()
	q.init()
	switch {
	case invalid:
		q.dropped[AuditDropInvalid]++
		return
	case len(q.rows) >= auditQueueCapacity:
		q.dropped[AuditDropQueueFull]++
		return
	case !q.allow(key, scale, elapsedClock()):
		q.dropped[AuditDropRateLimited]++
		return
	}
	q.rows = append(q.rows, row)
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// auditActorKey is who an event's rate is counted for: the user, or the
// named actor, and where the request came from.
func auditActorKey(a Audit) string {
	return a.ActorKind + "\x00" + AuditObjectID(a.ActorUserID) + "\x00" + a.ActorName + "\x00" + a.ClientAddr
}

// AuditDropped is how many queued events were dropped, by reason, since the
// process started.
func (s *Store) AuditDropped() map[string]uint64 {
	q := &s.auditQueue
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make(map[string]uint64, len(q.dropped))
	for k, v := range q.dropped {
		out[k] = v
	}
	return out
}

// RunAuditQueue appends the queued events until ctx ends: at most once a
// second, up to a batch in one transaction, each through the chained insert.
// A batch the database refuses is dropped and counted (write_failed). Each
// time the counts may have changed, dropped is called with them. Events
// still queued when ctx ends get one last batch (finalAuditFlush); the ones
// queued after it, or when the process ends without a stop, are lost.
func (s *Store) RunAuditQueue(ctx context.Context, dropped func(map[string]uint64)) {
	q := &s.auditQueue
	q.mu.Lock()
	q.init()
	wake := q.wake
	q.mu.Unlock()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	report := func() {
		if dropped != nil {
			dropped(s.AuditDropped())
		}
	}
	for {
		select {
		case <-ctx.Done():
			s.finalAuditFlush()
			report()
			return
		case <-wake:
		}
		select {
		case <-ctx.Done():
			s.finalAuditFlush()
			report()
			return
		case <-tick.C:
		}
		s.flushAuditQueue(ctx)
		report()
	}
}

// auditFinalFlushTimeout bounds the last batch a stopping loop writes.
const auditFinalFlushTimeout = 2 * time.Second

// finalAuditFlush appends what is still queued when the loop stops, within
// auditFinalFlushTimeout: a graceful stop keeps the refusals of its last
// second; a member whose writes already closed drops them (write_failed).
func (s *Store) finalAuditFlush() {
	ctx, cancel := context.WithTimeout(context.Background(), auditFinalFlushTimeout)
	defer cancel()
	s.flushAuditQueue(ctx)
}

// flushAuditQueue appends what is queued, a batch per transaction, and
// forgets the buckets that have filled up again.
func (s *Store) flushAuditQueue(ctx context.Context) {
	q := &s.auditQueue
	for {
		q.mu.Lock()
		n := min(len(q.rows), auditQueueBatch)
		batch := q.rows[:n:n]
		q.rows = q.rows[n:]
		if len(q.rows) == 0 {
			q.rows = nil
			now := elapsedClock()
			for k, b := range q.buckets {
				if b.tokens+now.Sub(b.at).Seconds()*auditActorRate*b.scale >= auditActorBurst*b.scale {
					delete(q.buckets, k)
				}
			}
		}
		q.mu.Unlock()
		if n == 0 {
			return
		}
		// Each run of rows of one tenant is one append, in queue order, so
		// the chain keeps the order the requests were answered in.
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			for start := 0; start < len(batch); {
				end := start + 1
				for end < len(batch) && batch[end].TenantID == batch[start].TenantID {
					end++
				}
				if err := appendAuditEvents(tx, s, batch[start:end]); err != nil {
					return err
				}
				start = end
			}
			return nil
		})
		if err == nil {
			tenants := make([]TenantID, 0, len(batch))
			for _, row := range batch {
				tenants = append(tenants, row.TenantID)
			}
			s.publishAuditEvents(tenants...)
		}
		if err != nil {
			q.mu.Lock()
			q.dropped[AuditDropWriteFailed] += uint64(n)
			q.mu.Unlock()
			if s.diagnosticLogger != nil {
				s.diagnosticLogger.Warn("audit events dropped: the batch was not written", "events", n, "err", err)
			}
		}
	}
}

// FlushAuditQueue appends what is queued now, as the loop's next tick would.
// Tests and the loop's stop use it; a request never does.
func (s *Store) FlushAuditQueue(ctx context.Context) { s.flushAuditQueue(ctx) }
