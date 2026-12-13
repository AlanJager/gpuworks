package store

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
)

func managementRolesOf(t *testing.T, s *Store, uuid string) []string {
	t.Helper()
	n, err := s.NodeByUUID(uuid)
	if err != nil {
		t.Fatal(err)
	}
	return DecodeStringList(n.ManagementRolesOff)
}

// addRole is a next function that switches one role off.
func addRole(role string) func([]string) []string {
	return func(current []string) []string {
		for _, r := range current {
			if r == role {
				return current
			}
		}
		return append(append([]string(nil), current...), role)
	}
}

func TestUpdateManagementRolesOffWritesOnlyChangedNodes(t *testing.T) {
	s := newTestStore(t)
	for _, uuid := range []string{"a", "b", "c"} {
		if _, err := s.RegisterNode(uuid, HashToken(uuid), uuid); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetNodeManagementRolesOff(testAudit, "b", []string{"compute"}); err != nil {
		t.Fatal(err)
	}
	sub := s.Bus.Subscribe(16, "node")
	defer sub.Close()

	// b already has the role off; a gains it; c is not named. a is named twice.
	n, err := s.UpdateManagementRolesOff(testAudit, []string{"a", "b", "a"}, addRole("compute"))
	if err != nil || n != 1 {
		t.Fatalf("updated %d, %v", n, err)
	}
	if got := managementRolesOf(t, s, "a"); !reflect.DeepEqual(got, []string{"compute"}) {
		t.Fatalf("a = %v", got)
	}
	if got := managementRolesOf(t, s, "c"); len(got) != 0 {
		t.Fatalf("c = %v", got)
	}
	var keys []string
	timeout := time.After(2 * time.Second)
	for len(keys) < 1 {
		select {
		case ev := <-sub.C():
			if ev.Reason == "management_roles" {
				keys = append(keys, ev.Key)
			}
		case <-timeout:
			t.Fatalf("published %v, want a", keys)
		}
	}
	sort.Strings(keys)
	if !reflect.DeepEqual(keys, []string{"a"}) {
		t.Fatalf("published %v", keys)
	}

	// The same set in another order is not a change.
	if err := s.SetNodeManagementRolesOff(testAudit, "a", []string{"serving", "compute"}); err != nil {
		t.Fatal(err)
	}
	reorder := func([]string) []string { return []string{"compute", "serving"} }
	if n, err := s.UpdateManagementRolesOff(testAudit, []string{"a"}, reorder); err != nil || n != 0 {
		t.Fatalf("reorder updated %d, %v", n, err)
	}
}

func TestUpdateManagementRolesOffIsAllOrNothing(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.RegisterNode("a", HashToken("a"), "a"); err != nil {
		t.Fatal(err)
	}
	_, err := s.UpdateManagementRolesOff(testAudit, []string{"a", "gone"}, addRole("serving"))
	var missing *ManagementRolesNotFoundError
	if !errors.As(err, &missing) || missing.UUID != "gone" || !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if got := managementRolesOf(t, s, "a"); len(got) != 0 {
		t.Fatalf("a changed although the batch failed: %v", got)
	}
	if err := s.SetNodeManagementRolesOff(testAudit, "gone", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("single missing node err = %v", err)
	}
}

// A batch over many nodes appends their events in one batch over one read
// of the chain's head: the statements it runs grow by the one update per
// changed node, not by a chain read and an insert per node
// (docs/dev/batch-operations.md). Each changed node still has its event.
//
//	go test -tags tenantguard ./internal/server/store -run TestManagementRolesBatchAppendsItsEventsInOneBatch
func TestManagementRolesBatchAppendsItsEventsInOneBatch(t *testing.T) {
	s := newTestStore(t)
	seed := func(prefix string, n int) []string {
		uuids := make([]string, n)
		for i := range uuids {
			uuids[i] = fmt.Sprintf("%s-%d", prefix, i)
			if _, err := s.RegisterNode(uuids[i], HashToken(uuids[i]), uuids[i]); err != nil {
				t.Fatal(err)
			}
		}
		return uuids
	}
	few, many := seed("few", 5), seed("many", 50)
	var statements atomic.Int64
	count := func(*gorm.DB) { statements.Add(1) }
	cb := s.DB().Callback()
	const hook = "test:count_role_statements"
	for _, register := range []func() error{
		func() error { return cb.Query().After("gorm:query").Register(hook, count) },
		func() error { return cb.Create().After("gorm:create").Register(hook, count) },
		func() error { return cb.Update().After("gorm:update").Register(hook, count) },
		func() error { return cb.Row().After("gorm:row").Register(hook, count) },
		func() error { return cb.Raw().After("gorm:raw").Register(hook, count) },
	} {
		if err := register(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = cb.Query().Remove(hook)
		_ = cb.Create().Remove(hook)
		_ = cb.Update().Remove(hook)
		_ = cb.Row().Remove(hook)
		_ = cb.Raw().Remove(hook)
	})
	run := func(uuids []string) int64 {
		t.Helper()
		statements.Store(0)
		changed, err := s.UpdateManagementRolesOff(testAudit, uuids, addRole("compute"))
		if err != nil || changed != len(uuids) {
			t.Fatalf("changed %d of %d: %v", changed, len(uuids), err)
		}
		return statements.Load()
	}
	before := len(storedAudit(t, s))
	small, large := run(few), run(many)
	if extra := large - small; extra != int64(len(many)-len(few)) {
		t.Fatalf("50 nodes ran %d statements and 5 ran %d: %d more for 45 more nodes, want one update each", large, small, extra)
	}
	if got := len(storedAudit(t, s)) - before; got != len(few)+len(many) {
		t.Fatalf("%d events, want one per changed node (%d)", got, len(few)+len(many))
	}
}
