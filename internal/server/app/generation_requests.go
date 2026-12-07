//go:build linux && dqlite

package app

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// generationRequestDrain bounds how long requests a business generation
// admitted may still run once it is withdrawn: the same as the process
// stop's request drain (ADR 0112), whatever the storage tier (ADR 0109
// decision 9, GWKS-801).
const generationRequestDrain = 5 * time.Second

// sessionRequest is a request that holds a connection for a session rather
// than one that finishes on its own: the agent's session, and any upgraded
// connection (a terminal). The generation ends them after the drain.
func sessionRequest(r *http.Request) bool {
	return r.URL.Path == agentConnectPath || r.Header.Get("Upgrade") != ""
}

// generationRequests is the set of requests one business generation
// admitted. A withdraw stops admitting first (the gate withdraws the
// handler); then drain lets the admitted business requests run for a bounded
// time and cuts what is left. A request cut before it wrote its response
// header is answered like a closed member, with a refusal code and
// Retry-After, not with whatever its handler makes of the cancellation (the
// proxy's bare 502).
type generationRequests struct {
	cut      context.Context
	cutNow   context.CancelFunc
	refusals *businessRefusals

	mu       sync.Mutex
	busy     int
	draining bool
	idleDone bool
	idle     chan struct{}
}

func newGenerationRequests(refusals *businessRefusals) *generationRequests {
	cut, cutNow := context.WithCancel(context.Background())
	return &generationRequests{cut: cut, cutNow: cutNow, refusals: refusals, idle: make(chan struct{})}
}

// drain stops admitting and waits until every admitted business request has
// ended or bound has passed, whichever is first, then cuts the requests that
// are left, sessions included. A bound of zero or less cuts at once. It
// returns at once; Done reports the cut. Only the first call counts.
func (q *generationRequests) drain(bound time.Duration) {
	q.mu.Lock()
	if q.draining {
		q.mu.Unlock()
		return
	}
	q.draining = true
	if q.busy == 0 {
		q.closeIdleLocked()
	}
	q.mu.Unlock()
	if bound <= 0 {
		q.cutNow()
		return
	}
	go func() {
		timer := time.NewTimer(bound)
		defer timer.Stop()
		select {
		case <-q.idle:
		case <-timer.C:
		case <-q.cut.Done():
		}
		q.cutNow()
	}()
}

// closeIdleLocked announces that no admitted request is left. Caller holds mu.
func (q *generationRequests) closeIdleLocked() {
	if !q.idleDone {
		q.idleDone = true
		close(q.idle)
	}
}

// Done is closed once the remaining requests were cut.
func (q *generationRequests) Done() <-chan struct{} { return q.cut.Done() }

// enter admits one business request. It reports false once the generation
// drains: nothing new joins what the drain waits for.
func (q *generationRequests) enter() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.draining {
		return false
	}
	q.busy++
	return true
}

func (q *generationRequests) leave() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.busy--
	if q.busy == 0 && q.draining {
		q.closeIdleLocked()
	}
}

// handler binds each request to the generation: it ends when the
// generation cuts it. The member's listeners outlive every generation, so
// without this a long-lived response would keep a withdrawn generation, and
// the store admission it holds, from ever draining.
func (q *generationRequests) handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q.serve(w, r, next)
	})
}

// serve runs one request through the generation as handler does. The
// member route's forwarded requests go through it too, so the leader counts
// and refuses them the same way (member_forward.go).
func (q *generationRequests) serve(w http.ResponseWriter, r *http.Request, next http.Handler) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if sessionRequest(r) {
		// A session holds its connection until the generation ends it;
		// it neither holds the drain open nor gets an answer once cut
		// (its connection may have been taken over).
		stop := context.AfterFunc(q.cut, cancel)
		defer stop()
		next.ServeHTTP(w, r.WithContext(ctx))
		return
	}
	if !q.enter() {
		q.refuse(w, r)
		return
	}
	defer q.leave()
	out := &generationResponse{inner: w, before: w.Header().Clone()}
	stop := context.AfterFunc(q.cut, func() {
		out.markCut()
		cancel()
	})
	defer stop()
	next.ServeHTTP(out, r.WithContext(ctx))
	// The handler has returned: a cut from now on leaves its answer alone.
	out.passes()
	out.finish(func(w http.ResponseWriter) { q.refuse(w, r) })
}

// serveAdmitted serves a request another member forwarded within the request
// set of the generation next serves, so it counts toward that generation's
// drain and is refused once the drain starts. admitted is nil, or returns
// nil, when no generation is open; next then serves it as it is.
func serveAdmitted(admitted func() *generationRequests, w http.ResponseWriter, r *http.Request, next http.Handler) {
	if admitted != nil {
		if q := admitted(); q != nil {
			q.serve(w, r, next)
			return
		}
	}
	next.ServeHTTP(w, r)
}

// refuse answers a request the generation does not take: its refusal code
// and a retryable not-ready answer.
func (q *generationRequests) refuse(w http.ResponseWriter, r *http.Request) {
	if q.refusals != nil {
		q.refusals.mark(w, r, refusalGenerationChanged)
	} else {
		w.Header().Set(businessRefusalHeader, refusalGenerationChanged)
	}
	answerNotReady(w)
}

// generationResponse passes a request's response through until the
// generation cuts it. Once cut, a response whose header was not written yet
// is replaced by the refusal: what the handler writes after the cut (its
// reading of the cancellation) is dropped, and the refusal is written when
// the handler returns. A response already started can only end.
type generationResponse struct {
	inner http.ResponseWriter
	// before is the inner writer's headers when the request came in: a
	// refusal drops what the handler set and keeps what came before it.
	before http.Header

	mu      sync.Mutex
	started bool
	cut     bool
}

func (o *generationResponse) markCut() {
	o.mu.Lock()
	if !o.started {
		o.cut = true
	}
	o.mu.Unlock()
}

// passes reports whether the handler's output still reaches the client,
// and marks the response started when it does.
func (o *generationResponse) passes() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cut {
		return false
	}
	o.started = true
	return true
}

func (o *generationResponse) Header() http.Header {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cut {
		// Headers set after the cut belong to the dropped answer.
		return http.Header{}
	}
	return o.inner.Header()
}

func (o *generationResponse) WriteHeader(status int) {
	if o.passes() {
		o.inner.WriteHeader(status)
	}
}

func (o *generationResponse) Write(p []byte) (int, error) {
	if o.passes() {
		return o.inner.Write(p)
	}
	return len(p), nil
}

func (o *generationResponse) Flush() {
	if o.passes() {
		if flusher, ok := o.inner.(http.Flusher); ok {
			flusher.Flush()
		}
	}
}

// Unwrap lets http.ResponseController reach the connection, for the
// session upgrade and deadlines.
func (o *generationResponse) Unwrap() http.ResponseWriter { return o.inner }

// finish writes the refusal if the request was cut before its response
// began.
func (o *generationResponse) finish(refuse func(http.ResponseWriter)) {
	o.mu.Lock()
	cut := o.cut
	o.mu.Unlock()
	if !cut {
		return
	}
	header := o.inner.Header()
	for key := range header {
		if _, ok := o.before[key]; !ok {
			delete(header, key)
		}
	}
	for key, values := range o.before {
		header[key] = values
	}
	refuse(o.inner)
}
