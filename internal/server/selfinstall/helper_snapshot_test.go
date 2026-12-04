package selfinstall

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The database helper beside the binary is part of what an upgrade
// replaces: the snapshot holds it, and every rollback puts it back with the
// binary (docs/adr/0108 decision 2, amended 2026-12-04; GWKS-698).

// helperOf is the helper beside layout's binary.
func helperOf(layout Layout) string { return filepath.Join(layout.Dir, helperName) }

// helperHook is a build's install hook that installs the helper travelling
// with the binary that runs it, as the enterprise build's does: through the
// runner, replacing the installed helper.
type helperHook struct{ body string }

func (h helperHook) Install(ctx context.Context, run Runner, layout Layout, _ string) error {
	return run.Run(ctx, Command{Path: "install-helper", Args: []string{h.body, helperOf(layout)}, Sudo: true})
}

func (helperHook) Uninstall(context.Context, Runner, Layout) error { return nil }

// withHelper is an installation of v1 with v1's helper beside the binary,
// and a fake runner that carries out install-helper.
func withHelper(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	writeFile(t, helperOf(h.layout), "old helper", 0o755)
	h.offline()
	next := h.run.on
	h.run.on = func(cmd Command) {
		if cmd.Path == "install-helper" {
			writeFile(t, cmd.Args[1], cmd.Args[0], 0o755)
		}
		if next != nil {
			next(cmd)
		}
	}
	return h
}

// A failed upgrade by the new release's binary, whose hook installed its own
// helper, rolls back to the old helper byte for byte, with the binary; the
// history records the rollback as the console does. On the base the hook ran
// before the snapshot, the snapshot held no helper, and the history had no
// rolled_back.
func TestUpgradeRollbackRestoresTheHelper(t *testing.T) {
	h := withHelper(t)
	h.installer.WithHooks(helperHook{body: "new helper"})
	archive := h.writeArchive("v2.0.0", []byte("new binary"))
	h.healthErr = errors.New("connection refused")

	report, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
	if err == nil || !report.RolledBack {
		t.Fatalf("upgrade = %+v, %v", report, err)
	}
	if got := readArchive(t, report.Backup)["bin/"+helperName]; got != "old helper" {
		t.Fatalf("snapshot helper = %q, want the one the upgrade replaced", got)
	}
	if got := readFile(t, helperOf(h.layout)); got != "old helper" {
		t.Fatalf("helper after the rollback = %q", got)
	}
	if got := readFile(t, h.layout.Binary()); got != "old binary" {
		t.Fatalf("binary after the rollback = %q", got)
	}
	entries := historyOf(t, h)
	if len(entries) != 1 || entries[0].Result != "failed" || !entries[0].RolledBack || !entries[0].ConfirmedRollback() {
		t.Fatalf("history = %+v, want a rolled-back failure", entries)
	}
}

// The hooks run after the snapshot, and a hook that fails there rolls back:
// the previous version runs again with its own helper.
func TestUpgradeRunsTheHooksAfterTheSnapshot(t *testing.T) {
	h := withHelper(t)
	h.installer.WithHooks(helperHook{body: "new helper"})
	archive := h.writeArchive("v2.0.0", []byte("new binary"))
	var helperAtSnapshot string
	h.run.on = func(next func(Command)) func(Command) {
		return func(cmd Command) {
			if cmd.String() == "sudo systemctl stop gpuworks" {
				helperAtSnapshot = readFileIfExists(helperOf(h.layout))
			}
			next(cmd)
		}
	}(h.run.on)
	if _, err := h.installer.Upgrade(context.Background(), archiveReq(archive)); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if helperAtSnapshot != "old helper" {
		t.Fatalf("helper when the service stopped = %q: the hook ran before the snapshot", helperAtSnapshot)
	}
	if !h.run.ranInOrder("sudo systemctl stop gpuworks", "sudo install-helper", "sudo systemctl daemon-reload", "sudo systemctl restart gpuworks") {
		t.Fatalf("order: %v", h.run.executed())
	}

	failing := withHelper(t)
	failing.installer.WithHooks(helperHook{body: "new helper"})
	failing.run.fail["sudo install-helper"] = errors.New("install: cannot create")
	report, err := failing.installer.Upgrade(context.Background(), archiveReq(failing.writeArchive("v2.0.0", []byte("new binary"))))
	if err == nil || !report.RolledBack || !strings.Contains(err.Error(), "before the binary was replaced") {
		t.Fatalf("upgrade with a failing hook = %+v, %v", report, err)
	}
	if got := readFile(t, failing.layout.Binary()); got != "old binary" || readFile(t, helperOf(failing.layout)) != "old helper" {
		t.Fatalf("binary %q after a failing hook", got)
	}
}

// The archive's helper goes in place with the binary on every upgrade by a
// build with the cluster runtime, and a rollback puts the old one back.
func TestUpgradeRollbackRestoresTheStagedHelper(t *testing.T) {
	h := withHelper(t)
	h.installer.WithServiceStoppedSteps(&fakeStoppedStep{t: t, h: h})
	archive := h.writeArchiveWith("v2.0.0", map[string]string{binaryName: "new binary", helperName: "new helper"})
	var helperAtStart string
	h.run.on = func(next func(Command)) func(Command) {
		return func(cmd Command) {
			if cmd.String() == "sudo systemctl restart gpuworks" && helperAtStart == "" {
				helperAtStart = readFileIfExists(helperOf(h.layout))
			}
			next(cmd)
		}
	}(h.run.on)
	h.healthErr = errors.New("connection refused")
	report, err := h.installer.Upgrade(context.Background(), archiveReq(archive))
	if err == nil || !report.RolledBack {
		t.Fatalf("upgrade = %+v, %v", report, err)
	}
	if helperAtStart != "new helper" {
		t.Fatalf("helper the new release started with = %q", helperAtStart)
	}
	if got := readFile(t, helperOf(h.layout)); got != "old helper" {
		t.Fatalf("helper after the rollback = %q", got)
	}
}

// The console's snapshot holds the helper, and both of its rollbacks (the
// starts used up, and a release that refuses the database) put it back.
func TestConsoleRollbacksRestoreTheHelper(t *testing.T) {
	stage := func(t *testing.T) *harness {
		h := newHarness(t, t.TempDir())
		h.writeExistingInstall("v1.0.0")
		writeFile(t, helperOf(h.layout), "old helper", 0o755)
		h.prepareInServiceDatabase()
		up, err := h.installer.StageInService(context.Background(), "v1.0.0", openArchive(t, h.writeArchive("v2.0.0", []byte("new binary"))), writeSnapshot("database"), "admin")
		if err != nil {
			t.Fatal(err)
		}
		if got := readArchive(t, up.Backup)["bin/"+helperName]; got != "old helper" {
			t.Fatalf("console snapshot helper = %q", got)
		}
		// The new release came with its own helper.
		writeFile(t, helperOf(h.layout), "new helper", 0o755)
		return h
	}
	t.Run("starts used up", func(t *testing.T) {
		h := stage(t)
		for start := 0; start <= maxUpgradeStarts; start++ {
			if _, err := GuardStart(h.layout, "v2.0.0", ModeSystemd, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if got := readFile(t, helperOf(h.layout)); got != "old helper" {
			t.Fatalf("helper = %q", got)
		}
	})
	t.Run("refused database", func(t *testing.T) {
		h := stage(t)
		guard, err := h.guardWith(refusingPolicy(h))
		if err == nil || !guard.RolledBack {
			t.Fatalf("guard = %+v, %v", guard, err)
		}
		if got := readFile(t, helperOf(h.layout)); got != "old helper" {
			t.Fatalf("helper = %q", got)
		}
	})
}

// A snapshot of an installation without a helper (the community build)
// holds none, and its restore leaves no helper behind.
func TestSnapshotWithoutAHelperHoldsNone(t *testing.T) {
	h := newHarness(t, t.TempDir())
	h.writeExistingInstall("v1.0.0")
	path, err := h.installer.createBackup(context.Background(), "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := readArchive(t, path)["bin/"+helperName]; ok {
		t.Fatal("a snapshot without a helper holds one")
	}
	if err := h.installer.restoreBackup(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(h.layout.Dir, helperName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a restore left a helper: %v", err)
	}
}
