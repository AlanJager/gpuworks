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
	idle     chan struct{}
}

func newGenerationRequests(refusals *businessRefusals) *generationRequests {
	cut, cutNow := context.WithCancel(context.Background())
	return &generationRequests{cut: cut, cutNow: cutNow, refusals: refusals, idle: make(chan struct{})}
}

// drain stops waiting once every admitted business request has ended or
// bound has passed, whichever is first, and then cuts the requests that are
// left, sessions included. A bound of zero or less cuts at once. It returns
// at once; Done reports the cut. Only the first call counts.
func (q *generationRequests) drain(bound time.Duration) {
	q.mu.Lock()
	if q.draining {
		q.mu.Unlock()
		return
	}
	q.draining = true
	if q.busy == 0 {
		close(q.idle)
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

// Done is closed once the remaining requests were cut.
func (q *generationRequests) Done() <-chan struct{} { return q.cut.Done() }

func (q *generationRequests) enter() {
	q.mu.Lock()
	q.busy++
	q.mu.Unlock()
}

func (q *generationRequests) leave() {
	q.mu.Lock()
	q.busy--
	if q.busy == 0 && q.draining {
		close(q.idle)
	}
	q.mu.Unlock()
}

// handler binds each request to the generation: it ends when the
// generation cuts it. The member's listeners outlive every generation, so
// without this a long-lived response would keep a withdrawn generation, and
// the store admission it holds, from ever draining.
func (q *generationRequests) handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		q.enter()
		defer q.leave()
		out := &generationResponse{inner: w}
		stop := context.AfterFunc(q.cut, func() {
			out.markCut()
			cancel()
		})
		defer stop()
		next.ServeHTTP(out, r.WithContext(ctx))
		out.finish(func(w http.ResponseWriter) {
			if q.refusals != nil {
				q.refusals.mark(w, r, refusalGenerationChanged)
			} else {
				w.Header().Set(businessRefusalHeader, refusalGenerationChanged)
			}
			answerNotReady(w)
		})
	})
}

// withinGeneration ends a request admitted by one business generation as
// soon as that generation's context ends, with no drain. A cut request that
// wrote nothing gets the closed member's answer.
func withinGeneration(generation context.Context, next http.Handler) http.Handler {
	q := newGenerationRequests(nil)
	context.AfterFunc(generation, func() { q.drain(0) })
	return q.handler(next)
}

// generationResponse passes a request's response through until the
// generation cuts it. Once cut, a response whose header was not written yet
// is replaced by the refusal: what the handler writes after the cut (its
// reading of the cancellation) is dropped, and the refusal is written when
// the handler returns. A response already started can only end.
type generationResponse struct {
	inner http.ResponseWriter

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
		delete(header, key)
	}
	refuse(o.inner)
}
