package credentialrotation

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// doctorAnswerBound is the D4 card's bound on one diagnostic call: an
// operator's diagnosis of a node answers within it, whatever happened to
// the node's session meanwhile.
const doctorAnswerBound = 20 * time.Second

// D4: a diagnosis of the rotated node that is still running on its agent
// when the token is regenerated answers within the card's bound: refused
// as the node being offline (the agent's call ended with the session), or the
// connection-only report that says the agent's checks need a connected
// agent (when the node was already offline by the time the call failed).
// One asked afterwards gets the agent's report.
func (w *world) rowDoctor() row {
	var (
		armed   atomic.Bool
		entered = make(chan struct{})
		once    sync.Once
	)
	// The agent's diagnosis reads the cards; the first read of a diagnosis
	// after arming waits until the agent's call is given up.
	hold := func(ctx context.Context) ([]proto.GPUInfo, error, bool) {
		if !armed.Load() || !calledFrom("/internal/agent/app.buildDoctorReportWith") {
			return nil, nil, false
		}
		armed.Store(false)
		once.Do(func() { close(entered) })
		<-ctx.Done()
		return nil, ctx.Err(), true
	}
	type answer struct {
		at     time.Time
		status int
		body   []byte
		err    error
	}
	// diagnose runs on its own goroutine too, so it reports instead of
	// failing the test; its client waits longer than the server's own
	// two-minute bound on the agent's call.
	diagnose := func() answer {
		req, err := http.NewRequest(http.MethodPost, w.env.URL()+"/api/v1/nodes/"+w.node(rotatedNode).UUID+"/doctor", strings.NewReader("{}"))
		if err != nil {
			return answer{time.Now(), 0, nil, err}
		}
		req.Header.Set("Authorization", "Bearer "+w.admin.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 3 * time.Minute}).Do(req)
		if err != nil {
			return answer{time.Now(), 0, nil, err}
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return answer{time.Now(), resp.StatusCode, body, err}
	}
	var answered chan answer
	return row{cell: "D4",
		before: func(t *testing.T) {
			w.node(rotatedNode).Prober.OnProbe(hold)
			armed.Store(true)
			answered = make(chan answer, 1)
			go func() { answered <- diagnose() }()
			select {
			case <-entered:
			case a := <-answered:
				t.Fatalf("the diagnosis answered before it read the cards: %d %s", a.status, a.body)
			case <-time.After(60 * time.Second):
				t.Fatal("the rotated node's agent did not start the diagnosis")
			}
		},
		after: func(t *testing.T, r rotation) {
			var a answer
			select {
			case a = <-answered:
			default:
				t.Fatalf("the diagnosis begun before the rotation has not answered %s after the regeneration answered", time.Since(r.revoked).Round(time.Second))
			}
			if a.err != nil {
				t.Fatalf("the diagnosis in flight: %v", a.err)
			}
			if a.at.Before(r.at) {
				t.Fatalf("the diagnosis answered before the regeneration: %d %s", a.status, a.body)
			}
			took := a.at.Sub(r.revoked)
			t.Logf("the diagnosis in flight answered %s after the regeneration answered: %d %s", took.Round(time.Millisecond), a.status, a.body)
			if took > doctorAnswerBound {
				t.Fatalf("the diagnosis in flight answered %s after the regeneration, want <= %s", took, doctorAnswerBound)
			}
			needsAgent := proto.CheckSkip + " " + messages.DoctorRequiresAgent
			switch a.status {
			case http.StatusConflict:
				var refused struct {
					Code string `json:"code"`
				}
				decode(t, a.body, &refused)
				// The node is offline from the regeneration on: the refusal
				// says so with the code its sibling node calls use, not a
				// generic conflict carrying the hub's own error text.
				if refused.Code != messages.ErrorNodeOffline {
					t.Fatalf("the diagnosis in flight was refused with code %q, want %s: %s", refused.Code, messages.ErrorNodeOffline, a.body)
				}
			case http.StatusOK:
				checks := doctorChecks(t, a.body)
				for _, stage := range []string{"host", "runtimes", "accelerators"} {
					if got := checks[stage]; got != needsAgent {
						t.Fatalf("the diagnosis in flight's %s check = %q, want the connection-only answer %q: %s", stage, got, needsAgent, a.body)
					}
				}
			default:
				t.Fatalf("the diagnosis in flight = %d %s, want a refusal with a code or the connection-only report", a.status, a.body)
			}
			after := diagnose()
			if after.err != nil || after.status != http.StatusOK {
				t.Fatalf("a diagnosis after the rotation = %d %s %v", after.status, after.body, after.err)
			}
			if got := doctorChecks(t, after.body)["host"]; got == needsAgent {
				t.Fatalf("a diagnosis after the rotation did not reach the agent: %s", after.body)
			}
		},
	}
}

// doctorChecks is a diagnosis's checks by stage, as "status code".
func doctorChecks(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	var report struct {
		Checks []struct {
			Stage  string `json:"stage"`
			Status string `json:"status"`
			Code   string `json:"code"`
		} `json:"checks"`
	}
	decode(t, raw, &report)
	out := map[string]string{}
	for _, c := range report.Checks {
		if _, ok := out[c.Stage]; !ok {
			out[c.Stage] = c.Status + " " + c.Code
		}
	}
	return out
}
