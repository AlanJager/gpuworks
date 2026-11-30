package agentupgrade

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type testTransport struct {
	mu          sync.Mutex
	connections map[string]Connection
	calls       []string
	pushErr     error
	pullErr     error
	push        func(context.Context) error
	onPush      func()
	// failFor fails the transfer to one node, as a broken link would.
	failFor map[string]error
}

func (f *testTransport) AgentUpgradeConnection(uuid string) (Connection, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.connections[uuid]
	return c, ok
}
func (f *testTransport) PushAgentUpgrade(ctx context.Context, uuid, session, name string, b []byte) error {
	f.mu.Lock()
	f.calls = append(f.calls, "push:"+uuid)
	err, fn, onPush := f.pushErr, f.push, f.onPush
	if failed, ok := f.failFor[uuid]; ok {
		err, fn = failed, nil
	}
	f.mu.Unlock()
	if onPush != nil {
		onPush()
	}
	if fn != nil {
		return fn(ctx)
	}
	return err
}
func (f *testTransport) RequestAgentUpgrade(_ context.Context, uuid, session string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "pull:"+uuid)
	return f.pullErr
}
func (f *testTransport) set(uuid string, c Connection) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connections[uuid] = c
}
func (f *testTransport) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }
func (f *testTransport) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

type fixture struct {
	s   *Service
	st  *store.Store
	tr  *testTransport
	gw  *testGateway
	now time.Time
	cfg Config
	// deployments maps a test's deployment number to the row servesOn created
	// (drain_fixture_test.go).
	deployments map[uint]uint
}

// newFixture is count nodes upgraded through one slot, the serial case;
// newSlotsFixture gives them more.
func newFixture(t *testing.T, count int, push bool) *fixture {
	t.Helper()
	return newSlotsFixture(t, count, push, 1)
}

func newSlotsFixture(t *testing.T, count int, push bool, slots int) *fixture {
	t.Helper()
	st, err := store.Open("file:"+t.Name()+"?mode=memory&cache=shared", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &fixture{st: st, tr: &testTransport{connections: map[string]Connection{}}, gw: &testGateway{}, now: time.Date(2026, 10, 29, 1, 0, 0, 0, time.UTC)}
	caps := []string{}
	if push {
		caps = []string{proto.CapUpgradePush}
	}
	for i := 1; i <= count; i++ {
		uuid := fmt.Sprintf("n%d", i)
		n, err := st.RegisterNode(uuid, store.HashToken(uuid), uuid)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.DB().Model(n).Updates(map[string]any{"agent_version": "old", "os": "linux", "arch": "amd64"}).Error; err != nil {
			t.Fatal(err)
		}
		f.tr.set(uuid, Connection{SessionID: "old-" + uuid, Version: "old", Ready: true, Caps: caps})
	}
	f.cfg = Config{TargetVersion: "target", ArtifactDir: filepath.Join(t.TempDir(), "artifacts"), Transport: f.tr, Gateway: f.gw, ReadBinary: func(string) ([]byte, error) { return []byte("verified-agent-binary"), nil }, Now: func() time.Time { return f.now }, TransferTimeout: time.Minute, ConfirmTimeout: time.Minute, PollInterval: time.Millisecond, DrainTimeout: time.Minute, DrainPoll: time.Millisecond, Slots: slots}
	f.s, err = New(st, f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// deploymentID is the store id of the fixture's deployment numbered dep.
func (f *fixture) deploymentID(dep uint) uint { return f.deployments[dep] }
func (f *fixture) create(t *testing.T, key string, uuids []string, source uint) RunView {
	t.Helper()
	p, err := f.s.Preview(context.Background(), uuids)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.s.Create(context.Background(), CreateRequest{NodeUUIDs: p.NodeUUIDs, ExpectedTargetVersion: p.TargetVersion, ExpectedManifestFingerprint: p.ManifestFingerprint, IdempotencyKey: key, RequestedBy: "admin", SourceRunID: source})
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func (f *fixture) tick(t *testing.T) {
	t.Helper()
	if err := f.s.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// pass is one reconcile pass and the dispatches it started, carried to their
// end: what the runner does between two ticks, in order.
func (s *Service) pass(ctx context.Context) error {
	err := s.reconcile(ctx)
	return errors.Join(err, s.dispatches.wait())
}
func (f *fixture) item(t *testing.T, id uint, uuid string) store.AgentUpgradeItem {
	t.Helper()
	i, err := f.st.AgentUpgradeItem(id, uuid)
	if err != nil {
		t.Fatal(err)
	}
	return *i
}
