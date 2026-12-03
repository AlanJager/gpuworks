package hub

import (
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// A session ends only through End (ADR 0110 decision 1): no exported Close is
// left for a caller to end it some other way.
//
//	go test ./internal/server/hub -count=1 -run '^TestSessionHasNoCloseBesideEnd$'
func TestSessionHasNoCloseBesideEnd(t *testing.T) {
	if _, ok := reflect.TypeOf(&Session{}).MethodByName("Close"); ok {
		t.Fatal("Session has an exported Close: every end goes through End(reason)")
	}
}

// laneLevelCloses are the functions outside session_end.go that may close a
// lane they were handed, by name: a retirement that cannot start or whose
// lane carries no stream any more. Each closes only a lane already taken off
// its session.
var laneLevelCloses = map[string]bool{
	"Session.retireLane":       true,
	"Session.drainRetiredLane": true,
}

// sessionConnectionCloses lists, as "file: Recv.Func", every call in src that
// closes one of a session's connections outside End: Close on a session's
// ysess, ctrl or data field, or on a value taken from one of them or from its
// lanes, in the same function.
func sessionConnectionCloses(fset *token.FileSet, file *ast.File, name string) []string {
	var found []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		where := fn.Name.Name
		if fn.Recv != nil && len(fn.Recv.List) == 1 {
			if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
				if id, ok := star.X.(*ast.Ident); ok {
					where = id.Name + "." + where
				}
			}
		}
		if laneLevelCloses[where] {
			continue
		}
		// Names bound in this function to a session connection.
		taken := map[string]bool{}
		isConnField := func(e ast.Expr) bool {
			sel, ok := e.(*ast.SelectorExpr)
			return ok && (sel.Sel.Name == "ysess" || sel.Sel.Name == "ctrl" || sel.Sel.Name == "data")
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for i, rhs := range x.Rhs {
					if i < len(x.Lhs) && isConnField(rhs) {
						if id, ok := x.Lhs[i].(*ast.Ident); ok {
							taken[id.Name] = true
						}
					}
				}
			case *ast.RangeStmt:
				if sel, ok := x.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "lanes" {
					if id, ok := x.Key.(*ast.Ident); ok {
						taken[id.Name] = true
					}
				}
			}
			return true
		})
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Close" {
				return true
			}
			id, isIdent := sel.X.(*ast.Ident)
			if isConnField(sel.X) || (isIdent && taken[id.Name]) {
				found = append(found, name+": "+where+" at "+fset.Position(call.Pos()).String())
			}
			return true
		})
	}
	return found
}

// Nothing but End closes a session's ctrl, its yamux or its data lanes (ADR
// 0110, verification "structure"): a second place that did would decide the
// lane's fate by itself again, which is how GWKS-655 closed a lane End would
// have retired. The lane-level functions are listed by name.
//
//	go test ./internal/server/hub -count=1 -run '^TestOnlyEndClosesASessionsConnections$'
func TestOnlyEndClosesASessionsConnections(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var found []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "session_end.go" {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		found = append(found, sessionConnectionCloses(fset, file, name)...)
	}
	sort.Strings(found)
	if len(found) != 0 {
		t.Fatalf("session connections closed outside End:\n%s", strings.Join(found, "\n"))
	}

	// The check sees each form it looks for.
	const src = `package hub
func (s *Session) a() { _ = s.ysess.Close() }
func (s *Session) b() { lane := s.data; _ = lane.Close() }
func (s *Session) c() { for l := range s.lanes { _ = l.Close() } }
func (s *Session) d() { _ = s.ctrl.Close() }
func (s *Session) retireLane() { lane := s.data; _ = lane.Close() }
`
	file, err := parser.ParseFile(fset, "probe.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := sessionConnectionCloses(fset, file, "probe.go"); len(got) != 4 {
		t.Fatalf("the check found %d of the 4 closes in the probe: %q", len(got), got)
	}
}

// Every reason End is called with has a row in the policy table, so no end
// falls back to the zero policy by accident.
func TestEveryEndReasonHasAPolicy(t *testing.T) {
	for _, reason := range []string{retireSessionClosed, endCtrlWriteFailed, endCtrlWriteTimeout, retireLeaderChanged,
		retireSessionReplaced, endHandshakeFailed, endRevoked, retireLaneReplaced, endLaneDead} {
		if _, ok := endPolicies[reason]; !ok {
			t.Errorf("end reason %q has no policy", reason)
		}
	}
}

// A data lane that attaches after its session ended gets the end's policy
// instead of being attached: retired for an agent that declared retirement
// and an end that retires, closed otherwise. Attached, it would stay bound to
// a session no member holds, and the agent would never dial a lane the new
// session can take (GWKS-645). The two production paths that reach attachData
// are covered over real connections in session_end_order_test.go.
//
//	go test ./internal/server/hub -count=1 -run '^TestALaneAttachedAfterTheEndGetsTheEndsPolicy$'
func TestALaneAttachedAfterTheEndGetsTheEndsPolicy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		declared bool
		reason   string
		retired  bool
	}{
		{"declared, session_closed", true, retireSessionClosed, true},
		{"declared, ctrl_write_failed", true, endCtrlWriteFailed, true},
		{"declared, leader_changed", true, retireLeaderChanged, true},
		{"declared, session_replaced", true, retireSessionReplaced, true},
		{"declared, ctrl_write_timeout", true, endCtrlWriteTimeout, false},
		{"declared, handshake_failed", true, endHandshakeFailed, false},
		{"declared, revoked", true, endRevoked, false},
		{"not declared, session_closed", false, retireSessionClosed, false},
		{"not declared, leader_changed", false, retireLeaderChanged, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortRetirePoll(t)
			f := &retireFixture{h: newTestHub(t), log: &retireLog{}}
			f.h.log = slog.New(slog.NewTextHandler(f.log, nil))
			t.Cleanup(f.h.StopSessions)
			uuid, _ := newTestNode(t, f.h.store)
			sess := f.newSession(t, uuid, "sess-a", tc.declared)
			sess.End(tc.reason)

			lane, agent := f.attachLane(t, sess)

			if got := sess.DataLaneState(); got != "none" {
				t.Fatalf("a lane was attached to a session that had ended: state %q", got)
			}
			if tc.retired {
				waitFor(t, 5*time.Second, func() bool { return agent.notices.Load() == 1 }, "the late lane's lane.retire notice")
				lines := f.log.lines("data lane retiring")
				if len(lines) != 1 || !strings.Contains(lines[0], "reason="+tc.reason) {
					t.Fatalf("retirement lines = %q", lines)
				}
				// No stream on it, so it closes at the next look.
				if !waitClosed(lane) {
					waitFor(t, 5*time.Second, lane.IsClosed, "the retired late lane to close")
				}
				return
			}
			if !waitClosed(lane) {
				t.Fatal("the late lane was not closed")
			}
			if n := agent.notices.Load(); n != 0 {
				t.Fatalf("a closed late lane got %d lane.retire notices", n)
			}
		})
	}
}

// register ends the session it replaces after releasing h.mu (ADR 0110
// decision 1): End must never run under the hub's lock, which every stream
// open, lookup and DropSessions takes. The test holds the old session's lane
// lock so its End blocks, and checks that the hub's lock is free meanwhile
// and the new session already holds the node. Run under -race.
//
//	go test ./internal/server/hub -count=1 -race -run '^TestRegisterEndsTheReplacedSessionOutsideTheHubLock$'
func TestRegisterEndsTheReplacedSessionOutsideTheHubLock(t *testing.T) {
	shortRetirePoll(t)
	f := &retireFixture{h: newTestHub(t), log: &retireLog{}}
	f.h.log = slog.New(slog.NewTextHandler(f.log, nil))
	t.Cleanup(f.h.StopSessions)
	uuid, _ := newTestNode(t, f.h.store)
	old := f.newSession(t, uuid, "sess-a", true)
	f.h.register(old)
	lane, agent := f.attachLane(t, old)
	next := f.newSession(t, uuid, "sess-b", true)
	t.Cleanup(func() { f.h.deregister(next); next.End(endRevoked) })

	old.dataMu.Lock()
	done := make(chan struct{})
	go func() {
		f.h.register(next)
		close(done)
	}()
	swapped := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && !swapped; {
		if f.h.mu.TryRLock() {
			swapped = f.h.sessions[uuid] == next
			f.h.mu.RUnlock()
		}
		if !swapped {
			time.Sleep(time.Millisecond)
		}
	}
	if !swapped {
		old.dataMu.Unlock()
		t.Fatal("the hub's lock stayed held, or the new session never took the node, while the old one was ending")
	}
	select {
	case <-done:
		old.dataMu.Unlock()
		t.Fatal("register returned before the replaced session ended")
	case <-time.After(50 * time.Millisecond):
	}
	old.dataMu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("register did not return")
	}
	if got := old.endedFor(); got != retireSessionReplaced {
		t.Fatalf("the replaced session ended for %q, want %q", got, retireSessionReplaced)
	}
	waitFor(t, 5*time.Second, func() bool { return agent.notices.Load() == 1 }, "the replaced lane's notice")
	if !waitClosed(lane) {
		waitFor(t, 5*time.Second, lane.IsClosed, "the replaced lane to close")
	}
}
