//go:build linux && dqlite && hamatrix

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// try sends one API request through the first live member that answers
// with want; any member forwards business to the leader.
// The error, when no member does, holds every member's.
func (c *handoverCluster) try(method, path string, body any, want int, out any) error {
	var errs []error
	for _, m := range c.live() {
		err := c.tryOn(m, method, path, body, want, out)
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		return errors.New("no member is live")
	}
	return errors.Join(errs...)
}

// handoverStatusError is a member's answer with a status other than the one
// asked for.
type handoverStatusError struct {
	method, path, member string
	code                 int
	body                 []byte
	// refused says the answer names why the member refused it and when to
	// ask again (proto.RefusalHeader or Retry-After): the "not here, now"
	// a client may send again.
	refused bool
	// refusal and retryAfter are those headers as answered; took is how
	// long the answer took. Every record of an answer carries them, so a
	// judge tells a refusal from a raw driver error (GWKS-799) and from a
	// documented "cannot commit" answer.
	refusal, retryAfter string
	took                time.Duration
}

func (e *handoverStatusError) Error() string {
	return fmt.Sprintf("%s %s through %s: %d after %s (refusal %q, Retry-After %q) %s", e.method, e.path, e.member, e.code, e.took.Round(time.Millisecond), e.refusal, e.retryAfter, e.body)
}

// refusedOnly reports whether every member that answered err's request
// refused it with a 503 that names a reason or a time to ask again, and at
// least one did.
func refusedOnly(err error) bool {
	if !onlyAnswered(err, http.StatusServiceUnavailable) {
		return false
	}
	var answers []*handoverStatusError
	var walk func(error)
	walk = func(err error) {
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, e := range joined.Unwrap() {
				walk(e)
			}
			return
		}
		var status *handoverStatusError
		if errors.As(err, &status) {
			answers = append(answers, status)
		}
	}
	walk(err)
	for _, a := range answers {
		if !a.refused {
			return false
		}
	}
	return len(answers) > 0
}

// onlyAnswered reports whether every member that answered err's request
// answered code, and at least one did; members that did not answer at all
// are not counted.
func onlyAnswered(err error, code int) bool {
	var answers []*handoverStatusError
	var walk func(error)
	walk = func(err error) {
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, e := range joined.Unwrap() {
				walk(e)
			}
			return
		}
		var status *handoverStatusError
		if errors.As(err, &status) {
			answers = append(answers, status)
		}
	}
	walk(err)
	for _, a := range answers {
		if a.code != code {
			return false
		}
	}
	return len(answers) > 0
}

// retryUnavailable sends a request a cell is judged on, again for up to
// bound while every member that answers refuses it with a reason and a time
// to ask again (refusedOnly): a member still starting, or one that does not
// lead. Any other answer, a 503 without a refusal reason among them, is the
// answer the cell gets (GWKS-799: such a 503 does not tell a client it may
// send again).
func (c *handoverCluster) retryUnavailable(method, path string, body any, want int, out any, bound time.Duration) error {
	for deadline := time.Now().Add(bound); ; time.Sleep(2 * time.Second) {
		err := c.try(method, path, body, want, out)
		if err == nil || !refusedOnly(err) || time.Now().After(deadline) {
			return err
		}
	}
}

// retrySetup sends a request that sets a row up or cleans one up, not one a
// cell is judged on, again for up to bound while every member answers 503,
// whatever the reason; each 503 is logged with logf (t.Logf, or a
// collector for a goroutine that may outlive its test) so the run keeps
// it. A DELETE answered 404 after a 503 is done: the first may have
// committed before its answer was lost.
func (c *handoverCluster) retrySetup(logf func(format string, args ...any), method, path string, body any, want int, out any, bound time.Duration) error {
	sent503 := false
	for deadline := time.Now().Add(bound); ; time.Sleep(2 * time.Second) {
		err := c.try(method, path, body, want, out)
		if err != nil && sent503 && method == http.MethodDelete && onlyAnswered(err, http.StatusNotFound) {
			return nil
		}
		if err == nil || !onlyAnswered(err, http.StatusServiceUnavailable) || time.Now().After(deadline) {
			return err
		}
		sent503 = true
		logf("setup or cleanup %s %s: every member answered 503, sending it again: %v", method, path, err)
	}
}

// tryOn sends one API request to member m; want 0 takes any 2xx.
func (c *handoverCluster) tryOn(m *clusterServeMember, method, path string, body any, want int, out any) error {
	var payload []byte
	if body != nil {
		payload, _ = json.Marshal(body)
	}
	req, err := http.NewRequest(method, "http://"+m.http+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	sent := time.Now()
	resp, err := handoverHTTP.Do(req)
	if err != nil {
		return err
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if want == 0 && (resp.StatusCode < 200 || resp.StatusCode > 299) || want != 0 && resp.StatusCode != want {
		refusal, retryAfter := resp.Header.Get(proto.RefusalHeader), resp.Header.Get("Retry-After")
		return &handoverStatusError{method: method, path: path, member: m.name, code: resp.StatusCode, body: bytes.TrimSpace(data),
			refused: refusal != "" || retryAfter != "", refusal: refusal, retryAfter: retryAfter, took: time.Since(sent)}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("%s %s: %w: %s", method, path, err, data)
		}
	}
	return nil
}

var handoverHTTP = &http.Client{Timeout: 30 * time.Second}

// api is try repeated until it answers want, for up to a minute: it sets up
// a scenario's state, not the work a cell judges, and around a leader change
// a member can refuse until it observes the new leader.
func (c *handoverCluster) api(t *testing.T, method, path string, body any, want int, out any) {
	t.Helper()
	var err error
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		if err = c.try(method, path, body, want, out); err == nil {
			return
		}
	}
	t.Fatal(err)
}

// noDataWithin is how soon a 503 without a refusal reason must be answered
// for the round to have no data on the cell rather than fail it (rule 13).
const noDataWithin = 5 * time.Second

// noData is a check's outcome when the round tells nothing about its cell:
// the cell is neither passed nor failed, and the record says why.
type noData struct{ err error }

func (n noData) Error() string { return "NO-DATA (rule 13): " + n.err.Error() }

func (n noData) Unwrap() error { return n.err }
