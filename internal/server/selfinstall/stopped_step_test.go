package selfinstall

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeStoppedStep is a ServiceStoppedStep that records what it saw: the
// installed binary when it was checked, the commands the installer had run
// before it was applied, and the account it was handed.
type fakeStoppedStep struct {
	t       *testing.T
	h       *harness
	pending bool
	failChk error
	failApp error

	checks       int
	checkedBin   string
	applies      int
	appliedAfter []string
	account      ServiceAccount
}

func (f *fakeStoppedStep) Check(_ context.Context, _ Runner, layout Layout, account ServiceAccount) (bool, error) {
	f.checks++
	f.checkedBin = readFileIfExists(layout.Binary())
	f.account = account
	return f.pending, f.failChk
}

func (f *fakeStoppedStep) Apply(ctx context.Context, run Runner, layout Layout, account ServiceAccount) error {
	f.applies++
	f.appliedAfter = f.h.run.executed()
	f.account = account
	if f.failApp != nil {
		return f.failApp
	}
	return run.Run(ctx, Command{Path: "stopped-step", Args: []string{"apply"}, As: &account})
}

func readFileIfExists(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(raw)
}

// existingWithStep is an installed v1 running under systemd as the service
// account, about to be repaired by a newer binary that carries step.
func existingWithStep(t *testing.T, step *fakeStoppedStep) (*harness, InstallRequest) {
	t.Helper()
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.users[DefaultServiceUser] = true
	h.installSelf("new binary")
	step.t, step.h = t, h
	h.installer.WithServiceStoppedSteps(step)
	req := h.quiet()
	// Keep the installed listen addresses: they are what the stop releases.
	req.Addr, req.AddrSet = "", false
	req.ServiceUser = DefaultServiceUser
	return h, req
}

func snapshotMembers(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	members := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return members
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		members[hdr.Name] = string(body)
	}
}

func onlyBackup(t *testing.T, dir string) string {
	t.Helper()
	entries, _ := filepath.Glob(filepath.Join(dir, "*.tar.gz"))
	if len(entries) != 1 {
		t.Fatalf("backups = %v, want exactly one snapshot", entries)
	}
	return entries[0]
}

// A step with work is checked against the old installation, then applied
// with the service stopped, after a snapshot of the old binary and database,
// as the service account, before the service starts.
func TestInstallRunsAPendingStoppedStepWithTheServiceStoppedAfterASnapshot(t *testing.T) {
	step := &fakeStoppedStep{pending: true}
	h, req := existingWithStep(t, step)

	h.mustInstall(req)

	if step.checks != 1 || step.checkedBin != "old binary" {
		t.Fatalf("checks = %d, binary at check = %q; want one check before the binary is replaced", step.checks, step.checkedBin)
	}
	if step.applies != 1 {
		t.Fatalf("applies = %d", step.applies)
	}
	if step.account.Name != DefaultServiceUser || step.account.UID != uint32(os.Getuid()) || step.account.GID != uint32(os.Getegid()) {
		t.Fatalf("account = %+v, want the service account with the service group", step.account)
	}
	if !h.run.ranInOrder("sudo systemctl stop gpuworks", "sudo systemctl daemon-reload", "sudo chown -R", "stopped-step apply", "sudo systemctl restart gpuworks") {
		t.Fatalf("order: %v", h.run.executed())
	}
	for _, cmd := range step.appliedAfter {
		if strings.HasPrefix(cmd, "sudo systemctl restart") || strings.HasPrefix(cmd, "sudo systemctl start") {
			t.Fatalf("the service was started before the step: %v", step.appliedAfter)
		}
	}
	members := snapshotMembers(t, onlyBackup(t, h.layout.BackupsDir))
	if members["bin/gpuworks"] != "old binary" || members["data/gpuworks.db"] != "old database" || members["data/master.key"] != "old key" {
		t.Fatalf("snapshot = %v, want the installation before install changed it", members)
	}
	if !strings.HasPrefix(filepath.Base(onlyBackup(t, h.layout.BackupsDir)), "v1.0.0") {
		t.Fatalf("snapshot %s is not named after the installed release", onlyBackup(t, h.layout.BackupsDir))
	}
}

// A failed step leaves the service stopped and says how to go back.
func TestInstallLeavesTheServiceStoppedWhenAStoppedStepFails(t *testing.T) {
	step := &fakeStoppedStep{pending: true, failApp: errors.New("conversion failed")}
	h, req := existingWithStep(t, step)

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "conversion failed") {
		t.Fatalf("err = %v", err)
	}
	snapshot := onlyBackup(t, h.layout.BackupsDir)
	if !strings.Contains(err.Error(), snapshot) || !strings.Contains(err.Error(), "left stopped") {
		t.Fatalf("err = %v, want the snapshot path and that the service stays stopped", err)
	}
	if h.run.ranInOrder("sudo systemctl stop gpuworks", "sudo systemctl restart gpuworks") {
		t.Fatalf("the service was started after a failed step: %v", h.run.executed())
	}
}

// A refused check changes nothing: not the binary, not the service.
func TestInstallRefusesBeforeChangingAnythingWhenAStoppedStepCheckFails(t *testing.T) {
	step := &fakeStoppedStep{failChk: errors.New("master.key is missing")}
	h, req := existingWithStep(t, step)
	before := readFile(t, h.layout.ConfigPath())

	_, err := h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "master.key is missing") {
		t.Fatalf("err = %v", err)
	}
	if got := readFile(t, h.layout.Binary()); got != "old binary" {
		t.Fatalf("binary = %q after a refused check", got)
	}
	if got := readFile(t, h.layout.ConfigPath()); got != before {
		t.Fatal("server.yaml changed after a refused check")
	}
	if h.run.ran("sudo systemctl stop gpuworks") || h.run.ran("sudo systemctl restart gpuworks") || step.applies != 0 {
		t.Fatalf("commands = %v, applies = %d", h.run.executed(), step.applies)
	}
}

// Without work a repair install is what it always was: no stop, no
// snapshot, no apply.
func TestInstallWithoutPendingWorkDoesNotStopTheService(t *testing.T) {
	step := &fakeStoppedStep{}
	h, req := existingWithStep(t, step)

	h.mustInstall(req)

	if step.checks != 1 || step.applies != 0 {
		t.Fatalf("checks = %d, applies = %d", step.checks, step.applies)
	}
	if h.run.ran("sudo systemctl stop gpuworks") {
		t.Fatalf("a repair without work stopped the service: %v", h.run.executed())
	}
	if backups, _ := filepath.Glob(filepath.Join(h.layout.BackupsDir, "*.tar.gz")); len(backups) != 0 {
		t.Fatalf("snapshots = %v", backups)
	}
}

// A cluster member is installed and upgraded by the cluster commands.
func TestInstallWithStoppedStepsRefusesAClusterMember(t *testing.T) {
	step := &fakeStoppedStep{pending: true}
	h, req := existingWithStep(t, step)
	writeFile(t, filepath.Join(h.layout.DataDir, "cluster-enrollment", "config.json"), "{}", 0o600)

	_, err := h.installer.Install(context.Background(), req)
	if !errors.Is(err, ErrClusterMember) {
		t.Fatalf("err = %v, want ErrClusterMember", err)
	}
	if got := readFile(t, h.layout.Binary()); got != "old binary" || step.checks != 0 || h.run.ran("sudo systemctl stop gpuworks") {
		t.Fatalf("binary = %q, checks = %d, commands = %v", got, step.checks, h.run.executed())
	}
}

// Something still serving the installation's address after the stop is not
// this service: refuse, restart what was running, change nothing.
func TestInstallRefusesAStoppedStepWhileTheAddressIsStillHeld(t *testing.T) {
	step := &fakeStoppedStep{pending: true}
	h, req := existingWithStep(t, step)
	req.SkipCheck = true
	addr := h.config().Listen.Console[0]
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	_, err = h.installer.Install(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "still in use") {
		t.Fatalf("err = %v", err)
	}
	if step.applies != 0 || readFile(t, h.layout.Binary()) != "old binary" {
		t.Fatalf("applies = %d, binary = %q", step.applies, readFile(t, h.layout.Binary()))
	}
	if !h.run.ranInOrder("sudo systemctl stop gpuworks", "sudo systemctl restart gpuworks") {
		t.Fatalf("the previous service was not started again: %v", h.run.executed())
	}
}

// Upgrade runs the steps of the binary running it, which belong to the old
// release; it never runs a stopped-service step.
func TestUpgradeRunsNoStoppedStep(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	h.offline()
	archive := h.writeArchive("v2.0.0", []byte("new binary"))
	step := &fakeStoppedStep{pending: true, t: t, h: h}
	h.installer.WithServiceStoppedSteps(step)

	if _, err := h.installer.Upgrade(context.Background(), archiveReq(archive)); err != nil {
		t.Fatalf("upgrade: %v (stderr: %s)", err, h.errOut.String())
	}
	if step.checks != 0 || step.applies != 0 {
		t.Fatalf("checks = %d, applies = %d", step.checks, step.applies)
	}
}

