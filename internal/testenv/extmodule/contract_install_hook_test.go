package extmodule

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/selfinstall"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

// hostFiles stands in for the installer's runner on a host whose files live
// under the test's directories: tee, rm and rmdir act on the paths they name
// as coreutils would, the server binary answers `version`, the process table
// holds no server, and every command is recorded.
type hostFiles struct {
	mu     sync.Mutex
	binary string
	cmds   []string
}

func (h *hostFiles) Run(_ context.Context, cmd selfinstall.Command) error {
	h.mu.Lock()
	h.cmds = append(h.cmds, cmd.String())
	h.mu.Unlock()
	switch {
	case cmd.Path == "mkdir" && len(cmd.Args) == 2 && cmd.Args[0] == "-p":
		return os.MkdirAll(cmd.Args[1], 0o755)
	case cmd.Path == "tee" && len(cmd.Args) == 1 && cmd.Stdin != nil:
		content, err := io.ReadAll(cmd.Stdin)
		if err != nil {
			return err
		}
		return os.WriteFile(cmd.Args[0], content, 0o644)
	case cmd.Path == "chmod" && len(cmd.Args) == 2:
		return os.Chmod(cmd.Args[1], 0o644)
	case cmd.Path == "rm" && len(cmd.Args) == 2 && cmd.Args[0] == "-f":
		if err := os.Remove(cmd.Args[1]); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	case cmd.Path == "rmdir" && len(cmd.Args) == 1:
		return os.Remove(cmd.Args[0])
	}
	return nil
}

func (h *hostFiles) Output(_ context.Context, cmd selfinstall.Command) (string, error) {
	h.mu.Lock()
	h.cmds = append(h.cmds, cmd.String())
	h.mu.Unlock()
	switch {
	case cmd.Path == h.binary && slices.Equal(cmd.Args, []string{"version"}):
		return "gpuworks v1.0.0 (deadbeef, 2026-01-01)\n", nil
	case cmd.Path == "ps":
		return "1 /sbin/init\n", nil
	}
	return "", nil
}

func (h *hostFiles) ran(line string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Contains(h.cmds, line)
}

// deviceHook is an extension's install hook: it writes a drop-in for the
// server's unit through selfinstall.WriteDropIn and declares it
// (selfinstall.DropInOwner), as the docs ask of every hook that does.
type deviceHook struct{}

const deviceDropIn = "acme-device"

func (deviceHook) Install(ctx context.Context, run selfinstall.Runner, layout selfinstall.Layout, _ string) error {
	return selfinstall.WriteDropIn(ctx, run, layout, deviceDropIn, "[Service]\nExecStartPre=+/usr/bin/true\n")
}

func (deviceHook) Uninstall(ctx context.Context, run selfinstall.Runner, layout selfinstall.Layout) error {
	return selfinstall.RemoveDropIn(ctx, run, layout, deviceDropIn)
}

type declaredDeviceHook struct{ deviceHook }

func (declaredDeviceHook) DropIns() []string { return []string{deviceDropIn} }

// systemdInstallation lays down what `gpuworks install` leaves under systemd:
// the binary, server.yaml, the unit running the binary as the service
// account, and the hook's drop-in written by its Install.
func systemdInstallation(t *testing.T, hook selfinstall.InstallHook) (selfinstall.Layout, *hostFiles) {
	t.Helper()
	canonical := func(dir string) string {
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	layout := selfinstall.NewLayout(filepath.Join(canonical(t.TempDir()), "server"), "", "")
	layout.UnitDir = canonical(t.TempDir())
	layout.LaunchdDir = canonical(t.TempDir())
	for _, dir := range []string{layout.Dir, layout.DataDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(layout.Binary(), []byte("server binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	if err := serverconfig.Write(layout.ConfigPath(), serverconfig.File{
		Listen:  serverconfig.Listen{Console: []string{addr}},
		DataDir: layout.DataDir,
		Log:     serverconfig.Log{File: layout.LogFile(), MaxSize: selfinstall.DefaultLogMaxSize, Keep: selfinstall.DefaultLogKeep},
	}, 0o664); err != nil {
		t.Fatal(err)
	}
	unit := selfinstall.RenderUnit(selfinstall.UnitConfig{Binary: layout.Binary(), ConfigPath: layout.ConfigPath(), DataDir: layout.DataDir, ServiceUser: selfinstall.DefaultServiceUser})
	if err := os.WriteFile(layout.UnitPath(), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	run := &hostFiles{binary: layout.Binary()}
	if err := hook.Install(context.Background(), run, layout, selfinstall.DefaultServiceUser); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(layout.DropInPath(deviceDropIn)); err != nil {
		t.Fatalf("the hook's drop-in was not written: %v", err)
	}
	return layout, run
}

func uninstallWith(layout selfinstall.Layout, run *hostFiles, hook selfinstall.InstallHook) (selfinstall.UninstallReport, error) {
	deps := selfinstall.Deps{
		Run:            run,
		Euid:           func() int { return 1000 },
		SystemdRunning: func() bool { return true },
		HasBinary:      func(string) bool { return true },
		StopTimeout:    time.Second,
	}
	streams := &selfinstall.IO{In: strings.NewReader(""), Out: io.Discard, Err: &bytes.Buffer{}, IsTerminal: func() bool { return false }}
	return selfinstall.New(layout, deps, streams).WithHooks(hook).Uninstall(context.Background(), selfinstall.UninstallRequest{Yes: true, KeepResources: true}, nil)
}

// An extension's install hook that writes a drop-in for the server's unit
// through WriteDropIn and declares it (DropInOwner) leaves a systemd
// installation that uninstall removes: the drop-in is recognised as the
// product's and goes with the unit, and the hook's Uninstall still runs. Left
// undeclared, the same drop-in makes uninstall refuse before it changes
// anything (docs/dev/extensions.md, docs/adr/0113-uninstall-removes-product-drop-ins.md).
//
//	go test ./internal/testenv/extmodule/ -run TestAnInstallHookDropInDoesNotBlockUninstall
func TestAnInstallHookDropInDoesNotBlockUninstall(t *testing.T) {
	t.Run("declared", func(t *testing.T) {
		hook := declaredDeviceHook{}
		layout, run := systemdInstallation(t, hook)
		report, err := uninstallWith(layout, run, hook)
		if err != nil {
			t.Fatalf("uninstall: %v", err)
		}
		for _, path := range []string{layout.UnitPath(), layout.DropInPath(deviceDropIn), filepath.Dir(layout.DropInPath(deviceDropIn)), layout.Binary()} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s remains after uninstall: %v", path, err)
			}
		}
		if !slices.Contains(report.Removed, layout.DropInPath(deviceDropIn)) {
			t.Errorf("removed = %q", report.Removed)
		}
		if !run.ran("sudo rm -f " + layout.DropInPath(deviceDropIn)) {
			t.Errorf("the drop-in was not removed through the runner: %q", run.cmds)
		}
	})
	t.Run("undeclared", func(t *testing.T) {
		hook := deviceHook{}
		layout, run := systemdInstallation(t, hook)
		_, err := uninstallWith(layout, run, hook)
		if !errors.Is(err, selfinstall.ErrServiceOverrides) || !strings.Contains(err.Error(), layout.DropInPath(deviceDropIn)) {
			t.Fatalf("err = %v", err)
		}
		for _, path := range []string{layout.UnitPath(), layout.DropInPath(deviceDropIn), layout.Binary()} {
			if _, err := os.Lstat(path); err != nil {
				t.Errorf("a refused uninstall removed %s: %v", path, err)
			}
		}
	})
}
