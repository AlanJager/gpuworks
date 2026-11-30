package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentapp "gpuworks.ai/gpuworks/internal/agent/app"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/runtime/kube"
	"gpuworks.ai/gpuworks/internal/agent/runtime/kube/kubeapi/kubefake"
	"gpuworks.ai/gpuworks/internal/proto"
)

func discardLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError + 100}))
}

func TestWriteTerminationLogWritesTheReason(t *testing.T) {
	path := filepath.Join(t.TempDir(), "termination-log")
	old := terminationLogPath
	terminationLogPath = path
	t.Cleanup(func() { terminationLogPath = old })
	writeTerminationLog("another gpuworks agent already runs here")
	got, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(got)) != "another gpuworks agent already runs here" {
		t.Fatalf("termination log = %q, %v", got, err)
	}
}

// fakeCensus is a kubeAcceleratorCensus a test controls directly.
type fakeCensus []proto.AcceleratorPresence

func (c fakeCensus) Vendors() []proto.AcceleratorPresence { return c }

// TestKubeCensusForPrefersAnOverride: a process test's GPUWORKS_FAKE_GPU_VENDORS
// substitute (cfg.AcceleratorHost) must be used in place of the real PCI
// bus census whenever one is given.
func TestKubeCensusForPrefersAnOverride(t *testing.T) {
	if _, ok := kubeCensusFor(nil).(*gpu.VendorCensus); !ok {
		t.Fatal("kubeCensusFor(nil) did not fall back to the real PCI bus census")
	}
	override := fakeCensus{{Vendor: "nvidia", Cards: 1}}
	if got := kubeCensusFor(override); got.(fakeCensus)[0].Vendor != "nvidia" {
		t.Fatalf("kubeCensusFor did not return the override: %#v", got)
	}
}

func TestKubeSupportedAccelerator(t *testing.T) {
	if _, ok := kubeSupportedAccelerator(nil); ok {
		t.Fatal("a nil census reported a supported accelerator")
	}
	if _, ok := kubeSupportedAccelerator(fakeCensus(nil)); ok {
		t.Fatal("an empty census reported a supported accelerator")
	}
	if _, ok := kubeSupportedAccelerator(fakeCensus{{Vendor: "apple", Cards: 1}}); ok {
		t.Fatal("a vendor this build cannot run on Kubernetes was reported supported")
	}
	if vendor, ok := kubeSupportedAccelerator(fakeCensus{{Vendor: "nvidia", Cards: 1}}); !ok || vendor != "nvidia" {
		t.Fatalf("kubeSupportedAccelerator = %q, %v, want nvidia", vendor, ok)
	}
}

// TestKubeCensusReadsTheNodesBusFromAPod: in the agent pod the census
// counts /sys as a container's and lists nothing, so the real census reads
// the node's bus through the host's root; a node with a supported card must
// not stand by.
func TestKubeCensusReadsTheNodesBusFromAPod(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1") // what every pod's environment carries
	root := t.TempDir()
	dir := filepath.Join(root, "sys/bus/pci/devices", "0000:01:00.0")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"vendor": "0x10de", "device": "0x26b9", "class": "0x030200", "numa_node": "0"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../../../../bus/pci/drivers/nvidia", filepath.Join(dir, "driver")); err != nil {
		t.Fatal(err)
	}
	if got := (&gpu.VendorCensus{}).Vendors(); len(got) != 0 {
		t.Fatalf("the pod's own view of the bus = %v; the census is expected to leave a container's bus out", got)
	}
	old := kubeHostRoot
	kubeHostRoot = root
	t.Cleanup(func() { kubeHostRoot = old })
	if vendor, ok := kubeSupportedAccelerator(kubeCensusFor(nil)); !ok || vendor != "nvidia" {
		t.Fatalf("census through the host root = %q, %v; want nvidia", vendor, ok)
	}
	if old != "/proc/1/root" {
		t.Fatalf("kubeHostRoot = %q; the agent pod runs with hostPID, so PID 1's root is the node's", old)
	}
}

// TestKubeStandByWithNoAcceleratorWaitsAndNeverEnrolls: the first thing a
// node with no accelerator on the bus yet does must not be an enrollment
// request — it stands by instead.
func TestKubeStandByWithNoAcceleratorWaitsAndNeverEnrolls(t *testing.T) {
	old := kubeStandByPoll
	kubeStandByPoll = 5 * time.Millisecond
	t.Cleanup(func() { kubeStandByPoll = old })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	stoodBy, err := kubeStandBy(ctx, discardLog(), t.TempDir(), fakeCensus(nil))
	if !stoodBy || err != nil || ctx.Err() == nil {
		t.Fatalf("kubeStandBy with no accelerator = %v, %v, want stood by until the deadline", stoodBy, err)
	}
}

// TestKubeStandByWithAnUnsupportedVendorWaits: a vendor on the bus this
// build has no Kubernetes profile for is the same as none at all.
func TestKubeStandByWithAnUnsupportedVendorWaits(t *testing.T) {
	old := kubeStandByPoll
	kubeStandByPoll = 5 * time.Millisecond
	t.Cleanup(func() { kubeStandByPoll = old })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	stoodBy, err := kubeStandBy(ctx, discardLog(), t.TempDir(), fakeCensus{{Vendor: "apple", Cards: 1}})
	if !stoodBy || err != nil || ctx.Err() == nil {
		t.Fatalf("kubeStandBy with an unsupported vendor = %v, %v, want stood by until the deadline", stoodBy, err)
	}
}

// TestKubeStandByWithASupportedAcceleratorEnrollsImmediately: a card whose
// CLI may well be broken must still enroll and report the failure, not
// stand by — stand-by keys on the bus, never on a CLI's answer.
func TestKubeStandByWithASupportedAcceleratorEnrollsImmediately(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stoodBy, err := kubeStandBy(ctx, discardLog(), t.TempDir(), fakeCensus{{Vendor: "nvidia", Cards: 1}})
	if stoodBy || err != nil {
		t.Fatalf("kubeStandBy with a supported accelerator = %v, %v, want it to enroll immediately", stoodBy, err)
	}
}

// TestKubeStandByWithAnExistingIdentityEnrollsImmediately: stand-by only
// applies before a state directory's first enrollment.
func TestKubeStandByWithAnExistingIdentityEnrollsImmediately(t *testing.T) {
	state := t.TempDir()
	t.Setenv("GPUWORKS_KUBE_ENROLL_TOKEN", "entry-tok")
	raw, _ := json.Marshal(kube.Identity{NodeUUID: "n-1", NodeToken: "tok-1", Entry: kube.EntryOf("entry-tok")})
	if err := os.WriteFile(filepath.Join(state, kube.IdentityFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stoodBy, err := kubeStandBy(ctx, discardLog(), state, fakeCensus(nil))
	if stoodBy || err != nil {
		t.Fatalf("kubeStandBy with an existing identity = %v, %v, want it to enroll immediately despite no accelerator on the bus", stoodBy, err)
	}
}

// TestKubeStandByRestartsOnceASupportedAcceleratorAppears: a node that
// stood by picks the appearance up on its next poll and hands off to
// kubeReexec, the same restart mechanism accelerator_choice.go uses.
func TestKubeStandByRestartsOnceASupportedAcceleratorAppears(t *testing.T) {
	old := kubeStandByPoll
	kubeStandByPoll = 5 * time.Millisecond
	t.Cleanup(func() { kubeStandByPoll = old })
	oldReexec := kubeReexec
	var reexecs int
	kubeReexec = func() error { reexecs++; return nil }
	t.Cleanup(func() { kubeReexec = oldReexec })

	census, looks := cardOnSecondLook()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stoodBy, err := kubeStandBy(ctx, discardLog(), t.TempDir(), census)
	if !stoodBy || err != nil || reexecs != 1 {
		t.Fatalf("kubeStandBy once an accelerator appears = %v, %v, reexecs=%d", stoodBy, err, reexecs)
	}
	if got := looks.Load(); got != 2 {
		t.Fatalf("kubeStandBy looked at the bus %d times, want the first look and one poll", got)
	}
}

// censusFunc adapts a function to kubeAcceleratorCensus.
type censusFunc func() []proto.AcceleratorPresence

func (f censusFunc) Vendors() []proto.AcceleratorPresence { return f() }

// cardOnSecondLook is a bus that is empty at the first look and has a
// supported card from the second look on. It counts looks rather than time:
// a timer that adds the card could fire before kubeStandBy's first look on
// a loaded host, and the node would then enroll at once instead of standing
// by.
func cardOnSecondLook() (kubeAcceleratorCensus, *atomic.Int32) {
	var looks atomic.Int32
	return censusFunc(func() []proto.AcceleratorPresence {
		if looks.Add(1) > 1 {
			return []proto.AcceleratorPresence{{Vendor: "nvidia", Cards: 1}}
		}
		return nil
	}), &looks
}

// TestKubeStandByReturnsAnErrorWhenReexecFails: a failed restart is
// reported rather than silently retried forever.
func TestKubeStandByReturnsAnErrorWhenReexecFails(t *testing.T) {
	old := kubeStandByPoll
	kubeStandByPoll = 5 * time.Millisecond
	t.Cleanup(func() { kubeStandByPoll = old })
	oldReexec := kubeReexec
	wantErr := errors.New("exec failed")
	kubeReexec = func() error { return wantErr }
	t.Cleanup(func() { kubeReexec = oldReexec })

	census, looks := cardOnSecondLook()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stoodBy, err := kubeStandBy(ctx, discardLog(), t.TempDir(), census)
	if !stoodBy || !errors.Is(err, wantErr) {
		t.Fatalf("kubeStandBy when kubeReexec fails = %v, %v, want the reexec error", stoodBy, err)
	}
	if got := looks.Load(); got != 2 {
		t.Fatalf("kubeStandBy looked at the bus %d times, want the first look and one poll", got)
	}
}

// acceleratorPreferenceFile mirrors internal/agent/app/accelerator_choice.go's
// private constant of the same name; cmd/gpuworks-agent has no access to it,
// so tests that set up a pre-existing preference duplicate its spelling.
const acceleratorPreferenceFile = "accelerator-preference"

func enrollServer(t *testing.T, nodeUUID string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		raw, _ := json.Marshal(kube.Identity{NodeUUID: nodeUUID, NodeToken: "tok-" + nodeUUID, IdleReturnSeconds: -1})
		_, _ = w.Write(raw)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestEnrollKubeNodeClearsThePreferenceOnlyWhenTheNodeUUIDChanges: a state
// directory's saved accelerator preference belongs to whichever cluster
// entry last enrolled it; a new entry enrolling the same hostPath (a new
// node UUID) must not inherit it, but re-enrolling as the same node must.
func TestEnrollKubeNodeClearsThePreferenceOnlyWhenTheNodeUUIDChanges(t *testing.T) {
	t.Setenv("GPUWORKS_KUBE_ENROLL_TOKEN", "tok")
	t.Setenv("GPUWORKS_KUBE_NODE_NAME", "gpu-1")
	k := kubefake.New(t, "gpuworks-system", "gpu-1")

	t.Run("first enrollment leaves an unrelated preference alone", func(t *testing.T) {
		state := t.TempDir()
		pref := filepath.Join(state, acceleratorPreferenceFile)
		if err := os.WriteFile(pref, []byte("nvidia\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		srv := enrollServer(t, "n-1")
		if _, err := enrollKubeNodeWith(context.Background(), discardLog(), agentapp.Config{ServerURL: srv.URL, StateDir: state}, k.Client()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(pref); err != nil {
			t.Fatalf("preference file after a node's first enrollment = %v, want it untouched", err)
		}
	})

	t.Run("re-enrolling the same node UUID keeps the preference", func(t *testing.T) {
		state := t.TempDir()
		raw, _ := json.Marshal(kube.Identity{NodeUUID: "n-1", NodeToken: "old"})
		if err := os.WriteFile(filepath.Join(state, kube.IdentityFile), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		pref := filepath.Join(state, acceleratorPreferenceFile)
		if err := os.WriteFile(pref, []byte("nvidia\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		srv := enrollServer(t, "n-1")
		if _, err := enrollKubeNodeWith(context.Background(), discardLog(), agentapp.Config{ServerURL: srv.URL, StateDir: state}, k.Client()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(pref); err != nil {
			t.Fatalf("preference file after re-enrolling the same node = %v, want it kept", err)
		}
	})

	t.Run("a new node UUID for this state directory clears the preference", func(t *testing.T) {
		state := t.TempDir()
		raw, _ := json.Marshal(kube.Identity{NodeUUID: "n-1", NodeToken: "old"})
		if err := os.WriteFile(filepath.Join(state, kube.IdentityFile), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		pref := filepath.Join(state, acceleratorPreferenceFile)
		if err := os.WriteFile(pref, []byte("nvidia\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		srv := enrollServer(t, "n-2")
		id, err := enrollKubeNodeWith(context.Background(), discardLog(), agentapp.Config{ServerURL: srv.URL, StateDir: state}, k.Client())
		if err != nil || id.NodeUUID != "n-2" {
			t.Fatalf("enrollKubeNodeWith = %+v, %v", id, err)
		}
		if _, err := os.Stat(pref); err == nil || !os.IsNotExist(err) {
			t.Fatalf("preference file after a new node UUID = %v, want it cleared", err)
		}
	})
}
