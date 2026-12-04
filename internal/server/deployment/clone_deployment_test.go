package deployment

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// cloneFixture is a stopped, sleeping deployment with node requirements, the
// original a clone copies.
func cloneFixture(t *testing.T) (*Service, *store.Store, *store.Deployment) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	original, err := st.CreateDeploymentWithRequirements(&store.Deployment{
		Name: "chat", ServedName: "chat", Engine: "vllm", Replicas: 2, State: store.DeployStopped, DesiredSleep: 1,
	}, nodelabel.Requirements{"zone": {"a", "b"}})
	if err != nil {
		t.Fatal(err)
	}
	return New(Deps{Store: st}), st, original
}

// A clone is a new active, awake deployment with the original's
// configuration and node requirements, named after it and served under a
// suffixed name, or under the name the caller gives.
func TestCloneCopiesTheDeploymentAndItsRequirements(t *testing.T) {
	svc, st, original := cloneFixture(t)
	cloning, err := svc.Clone(original.ID)
	if err != nil {
		t.Fatal(err)
	}
	created, err := cloning.Create("")
	if err != nil {
		t.Fatal(err)
	}
	if created.ID == original.ID || created.Name != "chat-clone" || created.State != store.DeployActive || created.DesiredSleep != 0 ||
		created.Replicas != 2 || created.Engine != "vllm" {
		t.Fatalf("clone = %+v", created)
	}
	if !regexp.MustCompile(`^chat-[a-z0-9]{4}$`).MatchString(created.ServedName) {
		t.Fatalf("clone serves %q, want chat with a four-character suffix", created.ServedName)
	}
	reqs, err := st.DeploymentRequirements(created.ID)
	if err != nil || strings.Join(reqs["zone"], ",") != "a,b" {
		t.Fatalf("clone requirements = %v, %v", reqs, err)
	}

	named, err := cloning.Create("  copy  ")
	if err != nil || named.Name != "copy" || named.ServedName != "copy" {
		t.Fatalf("named clone = %+v, %v", named, err)
	}
	// The name is taken now, so a second copy under it is refused.
	if _, err := cloning.Create("copy"); KindOf(err) != KindConflict || !containsProductCode(err, messages.ErrorServedNameInUse) {
		t.Fatalf("a copy under a served name in use = %v, want %s", err, messages.ErrorServedNameInUse)
	}
}

// A missing original reads as not found; a name that is not valid text is
// a wrong request, and nothing is written for it.
func TestCloneRefusesAMissingOriginalAndAnInvalidName(t *testing.T) {
	svc, st, original := cloneFixture(t)
	if _, err := svc.Clone(original.ID + 100); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("clone of a missing deployment = %v, want ErrNotFound", err)
	}
	cloning, err := svc.Clone(original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cloning.Create("bad\x00name"); KindOf(err) != KindInvalid || !containsProductCode(err, messages.ErrorFieldInvalid) {
		t.Fatalf("clone named with a control character = %v, want %s", err, messages.ErrorFieldInvalid)
	}
	if _, err := cloning.Create(strings.Repeat("x", MaxNameRunes+1)); KindOf(err) != KindInvalid {
		t.Fatalf("clone with a name over the limit = %v, want a wrong request", err)
	}
	deps, err := st.ListDeployments()
	if err != nil || len(deps) != 1 {
		t.Fatalf("deployments after refused clones = %d, %v; want the original only", len(deps), err)
	}
}
