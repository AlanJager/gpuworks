package selfinstall

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// declaringHook is a fakeHook that declares the drop-in it writes, as the
// server's host identity hook and an extension's hooks do.
type declaringHook struct{ *fakeHook }

func (d declaringHook) DropIns() []string { return []string{d.name} }

// currentHostIdentity and releasedHostIdentity stand for the two contents the
// core's host-identity.conf has had: the system-tool steps of today and the
// v26.12.0 drop-in that ran the protected copy host-identity-exec. Neither
// sets an ownership key, and uninstall must recognise both.
const (
	currentHostIdentity = "# Written by gpuworks install: copies the host identity files only root may read.\n[Service]\n" +
		"Environment=GPUWORKS_HOST_IDENTITY_DIR=/run/gpuworks/host-identity.gpuworks.service\n" +
		"ExecStartPre=-+/usr/bin/install -d -m 0755 -o root -g root /run/gpuworks\n"
	releasedHostIdentity = "# Written by gpuworks install: reads the host identity facts only root may read.\n[Service]\n" +
		"ExecStartPre=-+/etc/systemd/system/gpuworks.service.d/host-identity-exec host-identity --write /run/gpuworks/host-identity.json --group gpuworks\n"
)

// systemdDropInFixture is an installation under systemd whose install wrote
// the drop-ins in files (name without .conf -> content) beside its unit, for
// real, as the hooks' tee does, and an installer whose hooks declare the
// names in declared.
func systemdDropInFixture(t *testing.T, files map[string]string, declared ...string) (*harness, *hookLog) {
	t.Helper()
	h := uninstallFixture(t)
	log := &hookLog{}
	var hooks []InstallHook
	for _, name := range declared {
		hooks = append(hooks, declaringHook{&fakeHook{name: name, log: log, dropIn: "[Service]\n"}})
	}
	h.installer.WithHooks(hooks...)
	for name, content := range files {
		writeFile(t, filepath.Join(h.layout.UnitPath()+".d", name+".conf"), content, 0o644)
	}
	return h, log
}

func uninstallYes(h *harness) (UninstallReport, error) {
	return h.installer.Uninstall(context.Background(), UninstallRequest{Resources: emptyUninstallResources, Yes: true}, nil)
}

// GWKS-610: a systemd installation whose hooks wrote drop-ins could not be
// uninstalled. The product's drop-ins, under either content the core's has
// had and kill-mode.conf, go with the unit, then their directory.
func TestUninstallRemovesTheProductsDropInsWithTheUnit(t *testing.T) {
	for _, hostIdentity := range []string{currentHostIdentity, releasedHostIdentity} {
		h, log := systemdDropInFixture(t, map[string]string{
			"host-identity":    hostIdentity,
			"acme-device":      "[Service]\nExecStartPre=+/usr/bin/true\n",
			KillModeDropInName: KillModeDropIn,
		}, "host-identity", "acme-device")
		dir := h.layout.UnitPath() + ".d"
		report, err := uninstallYes(h)
		if err != nil {
			t.Fatalf("uninstall: %v", err)
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("drop-in directory remains: %v", err)
		}
		for _, name := range []string{"acme-device", "host-identity", KillModeDropInName} {
			if !slices.Contains(report.Removed, filepath.Join(dir, name+".conf")) {
				t.Errorf("removed = %q, missing %s", report.Removed, name)
			}
		}
		if !h.run.ranInOrder("sudo rm -f "+h.layout.UnitPath(), "sudo rm -f "+filepath.Join(dir, "acme-device.conf"),
			"sudo rmdir "+dir, "sudo systemctl daemon-reload", "sudo hook-acme-device uninstall") {
			t.Fatalf("uninstall order: %v", h.run.executed())
		}
		if got := log.list(); !slices.Equal(got, []string{"uninstall acme-device", "uninstall host-identity"}) {
			t.Fatalf("hook calls = %q", got)
		}
		assertUninstallAbsent(t, h.layout.UnitPath(), h.layout.Binary())
	}
}

// Anything uninstall does not recognise as the product's still refuses,
// before anything is stopped or removed, and the error names each file.
func TestUninstallRefusesDropInsItDoesNotRecognise(t *testing.T) {
	cases := map[string]struct {
		files   map[string]string
		refused []string
	}{
		"undeclared extension drop-in": {map[string]string{"host-identity": currentHostIdentity, "acme-device": "[Service]\n"}, []string{"acme-device"}},
		"operator override":            {map[string]string{"host-identity": currentHostIdentity, "override": "[Service]\nNice=5\n"}, []string{"override"}},
		"product name sets ExecStart":  {map[string]string{"host-identity": "[Service]\nExecStart=\nExecStart=/other/service\n"}, []string{"host-identity"}},
		"product name sets User":       {map[string]string{"host-identity": "[Service]\nUser = someone\n"}, []string{"host-identity"}},
		"product name continues Group": {map[string]string{KillModeDropInName: "[Service]\nKillMode=mixed\nGroup\\\n=wheel\n"}, []string{KillModeDropInName}},
		"product name sets data dir":   {map[string]string{"host-identity": "[Service]\nEnvironment=\"GPUWORKS_DATA_DIR=/srv/other\"\n"}, []string{"host-identity"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h, log := systemdDropInFixture(t, c.files, "host-identity")
			before := uninstallSnapshot(t, h.layout.UnitDir)
			_, err := uninstallYes(h)
			if !errors.Is(err, ErrServiceOverrides) {
				t.Fatalf("err = %v, want ErrServiceOverrides", err)
			}
			for file := range c.files {
				path := filepath.Join(h.layout.UnitPath()+".d", file+".conf")
				if named := strings.Contains(err.Error(), path); named != slices.Contains(c.refused, file) {
					t.Errorf("error names %s: %v, want %v: %v", path, named, !named, err)
				}
			}
			if h.run.ran("sudo systemctl stop") || len(log.list()) != 0 {
				t.Fatalf("a refused uninstall acted: %v %q", h.run.executed(), log.list())
			}
			if after := uninstallSnapshot(t, h.layout.UnitDir); !mapsEqual(before, after) {
				t.Fatalf("unit directory changed:\n%v\n%v", before, after)
			}
		})
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// The product writes only beside the unit: its name in another search path
// or a prefix directory is an override.
func TestUninstallOverridesProductNamesElsewhereAreOverrides(t *testing.T) {
	root := t.TempDir()
	unit := filepath.Join(root, "etc", "gpuworks.service")
	for _, dir := range []string{filepath.Join(root, "run", "gpuworks.service.d"), filepath.Join(root, "etc", "service.d")} {
		writeFile(t, filepath.Join(dir, "host-identity.conf"), "[Service]\n", 0o644)
		err := CheckUninstallServiceOverrides(unit, []string{"host-identity"}, filepath.Join(root, "etc"), filepath.Join(root, "run"))
		if !errors.Is(err, ErrServiceOverrides) || !strings.Contains(err.Error(), dir) {
			t.Fatalf("%s: err = %v", dir, err)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	// Beside the unit it is the product's, even when that directory is also
	// one of the search paths (/etc/systemd/system in production).
	writeFile(t, filepath.Join(root, "etc", "gpuworks.service.d", "host-identity.conf"), "[Service]\n", 0o644)
	if err := CheckUninstallServiceOverrides(unit, []string{"host-identity"}, filepath.Join(root, "etc")); err != nil {
		t.Fatal(err)
	}
	// A link carrying the product's name is not a file the product wrote.
	link := filepath.Join(root, "etc", "gpuworks.service.d", "kill-mode.conf")
	if err := os.Symlink(filepath.Join(root, "elsewhere"), link); err != nil {
		t.Fatal(err)
	}
	if err := CheckUninstallServiceOverrides(unit, []string{"host-identity", "kill-mode"}, filepath.Join(root, "etc")); !errors.Is(err, ErrServiceOverrides) {
		t.Fatalf("symlinked product drop-in: err = %v", err)
	}
}

// An edited product drop-in that leaves the ownership keys alone goes with
// the unit, as install and upgrade overwrite it, and the plan names it.
func TestUninstallRemovesAnEditedProductDropInAndPlansIt(t *testing.T) {
	h, _ := systemdDropInFixture(t, map[string]string{"host-identity": currentHostIdentity + "Environment=FOO=1\n"}, "host-identity")
	path := filepath.Join(h.layout.UnitPath()+".d", "host-identity.conf")
	h.terminal, h.stdin = true, "y\n"
	if _, err := h.installer.Uninstall(context.Background(), UninstallRequest{Resources: emptyUninstallResources}, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.out.String(), "remove: "+path+"\n") {
		t.Fatalf("plan does not name %s:\n%s", path, h.out.String())
	}
	assertUninstallAbsent(t, path)
}

// A file that is not a drop-in keeps its directory, which the report keeps.
func TestUninstallKeepsADropInDirectoryWithOtherFiles(t *testing.T) {
	h, _ := systemdDropInFixture(t, map[string]string{"host-identity": currentHostIdentity}, "host-identity")
	dir := h.layout.UnitPath() + ".d"
	writeFile(t, filepath.Join(dir, "README"), "notes", 0o644)
	report, err := uninstallYes(h)
	if err != nil {
		t.Fatal(err)
	}
	assertUninstallAbsent(t, filepath.Join(dir, "host-identity.conf"))
	if !fileExists(filepath.Join(dir, "README")) || !slices.Contains(report.Kept, dir) {
		t.Fatalf("kept = %q", report.Kept)
	}
}

// A retry after an uninstall that removed the unit and stopped before the
// drop-ins removes the product's and keeps every other, without refusing.
func TestUninstallRetryRemovesProductDropInsLeftWithoutAUnit(t *testing.T) {
	h, _ := systemdDropInFixture(t, map[string]string{"host-identity": currentHostIdentity, "override": "[Service]\nNice=5\n"}, "host-identity")
	h.supervisedByNohup()
	dir := h.layout.UnitPath() + ".d"
	report, err := uninstallYes(h)
	if err != nil {
		t.Fatal(err)
	}
	if report.Mode != ModeNohup {
		t.Fatalf("mode = %s", report.Mode)
	}
	assertUninstallAbsent(t, filepath.Join(dir, "host-identity.conf"))
	override := filepath.Join(dir, "override.conf")
	if !fileExists(override) || !slices.Contains(report.Kept, override) || !slices.Contains(report.Removed, filepath.Join(dir, "host-identity.conf")) {
		t.Fatalf("removed = %q, kept = %q", report.Removed, report.Kept)
	}
}

// A unit directory whose unit belongs to another installation is left alone.
func TestUninstallLeavesAnotherInstallationsDropIns(t *testing.T) {
	h, _ := systemdDropInFixture(t, map[string]string{"host-identity": currentHostIdentity}, "host-identity")
	writeFile(t, h.layout.UnitPath(), RenderUnit(UnitConfig{Binary: "/srv/other/gpuworks", ConfigPath: "/srv/other/server.yaml", DataDir: "/srv/other/data"}), 0o644)
	if _, err := uninstallYes(h); err != nil {
		t.Fatal(err)
	}
	if !fileExists(filepath.Join(h.layout.UnitPath()+".d", "host-identity.conf")) {
		t.Fatal("another installation's drop-in was removed")
	}
}

func TestUninstallDryRunListsProductDropInsAndChangesNothing(t *testing.T) {
	h, _ := systemdDropInFixture(t, map[string]string{"host-identity": currentHostIdentity}, "host-identity")
	before := uninstallSnapshot(t, h.layout.UnitDir)
	report, err := h.installer.Uninstall(context.Background(), UninstallRequest{Resources: emptyUninstallResources, DryRun: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(report.Removed, filepath.Join(h.layout.UnitPath()+".d", "host-identity.conf")) {
		t.Fatalf("removed = %q", report.Removed)
	}
	if after := uninstallSnapshot(t, h.layout.UnitDir); !mapsEqual(before, after) {
		t.Fatal("a dry run changed the unit directory")
	}
}

func TestUninstallRefusesAClusterMember(t *testing.T) {
	h, log := systemdDropInFixture(t, map[string]string{"host-identity": currentHostIdentity}, "host-identity")
	writeFile(t, filepath.Join(h.layout.DataDir, "cluster-enrollment", "config.json"), "{}", 0o600)
	before := uninstallSnapshot(t, h.layout.UnitDir, h.layout.Dir)
	if _, err := uninstallYes(h); !errors.Is(err, ErrClusterMember) {
		t.Fatalf("err = %v", err)
	}
	if h.run.ran("sudo") || len(log.list()) != 0 {
		t.Fatalf("a refused uninstall acted: %v", h.run.executed())
	}
	if after := uninstallSnapshot(t, h.layout.UnitDir, h.layout.Dir); !mapsEqual(before, after) {
		t.Fatal("a refused uninstall changed files")
	}
}

func TestWriteDropInRefusesOwnershipKeysAndRunsNothing(t *testing.T) {
	run := newFakeRunner()
	layout := Layout{Dir: "/opt/gpuworks", UnitDir: t.TempDir()}
	if err := WriteDropIn(context.Background(), run, layout, "acme", "[Service]\nExecStart=\nExecStart=/bin/sh\n"); !errors.Is(err, ErrDropInSetsOwnership) {
		t.Fatalf("err = %v", err)
	}
	if got := run.executed(); len(got) != 0 {
		t.Fatalf("commands ran: %v", got)
	}
}

func TestCheckDropInContentReadsKeysAsSystemdDoes(t *testing.T) {
	allowed := []string{
		"",
		"[Service]\nExecStartPre=-+/usr/bin/install -d /run/gpuworks\nExecStartPost=/bin/true\n",
		"[Service]\n# User=root\n; Group=wheel\nNice=5\n",
		"[Service]\nEnvironment=FOO=1 BAR=2\nSupplementaryGroups=ukey\n",
		// A continuation becomes a space, so "Exec Start" is no key.
		"[Service]\nExec\\\nStart=/bin/sh\n",
		KillModeDropIn,
	}
	for _, content := range allowed {
		if err := CheckDropInContent(content); err != nil {
			t.Errorf("%q: %v", content, err)
		}
	}
	refused := []string{
		"[Service]\nExecStart=/bin/sh\n",
		"[Service]\n  ExecStart =/bin/sh\n",
		"[Service]\nUser=root\n",
		"[Service]\nGroup\t= wheel\n",
		"[Service]\nDynamicUser=yes\n",
		"[Service]\nGroup=\\\nwheel\n",
		"[Service]\nNice=5\nUser\\\n=x\n",
		"[Service]\nUser=\\\n# a comment inside the continuation\nroot\n",
		// systemd that skips the comment reads User=x as part of Nice's
		// value; one that does not reads it as an assignment of its own.
		"[Service]\nNice=5 \\\n# a comment inside the continuation\nUser=x\n",
		"[Service]\nEnvironment=FOO=1 GPUWORKS_DATA_DIR=/srv\n",
		"[Service]\r\nUser=root\r\n",
	}
	for _, content := range refused {
		if err := CheckDropInContent(content); !errors.Is(err, ErrDropInSetsOwnership) {
			t.Errorf("%q: err = %v", content, err)
		}
	}
}

// The names uninstall recognises: kill-mode, then each name a hook declares,
// once; a hook that declares nothing adds nothing, nor does a bad name.
func TestProductDropInNames(t *testing.T) {
	h := newHarness(t, t.TempDir())
	log := &hookLog{}
	h.installer.WithHooks(
		declaringHook{&fakeHook{name: "host-identity", log: log}},
		&fakeHook{name: "plain", log: log},
		declaringHook{&fakeHook{name: "host-identity", log: log}},
		declaringHook{&fakeHook{name: "Bad Name", log: log}},
	)
	if got := h.installer.productDropInNames(); !slices.Equal(got, []string{KillModeDropInName, "host-identity"}) {
		t.Fatalf("names = %q", got)
	}
}

// confirmHook is a terminal answer that runs act while the operator reads
// the plan, then answers yes.
type confirmHook struct {
	act  func()
	done bool
}

func (c *confirmHook) Read(p []byte) (int, error) {
	if !c.done {
		c.done = true
		c.act()
	}
	return copy(p, "y\n"), nil
}

// A drop-in that appears while the operator reads the plan is not in the
// confirmed plan: a product-named one that passes the check is kept and
// reported, never removed unconfirmed, and its directory stays.
func TestUninstallKeepsAProductDropInAddedAfterConfirmation(t *testing.T) {
	h, _ := systemdDropInFixture(t, map[string]string{"host-identity": currentHostIdentity}, "host-identity")
	dir := h.layout.UnitPath() + ".d"
	late := filepath.Join(dir, KillModeDropInName+".conf")
	h.terminal = true
	h.io.In = &confirmHook{act: func() { writeFile(t, late, KillModeDropIn, 0o644) }}
	report, err := h.installer.Uninstall(context.Background(), UninstallRequest{Resources: emptyUninstallResources}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(h.out.String(), "remove: "+late) {
		t.Fatalf("the plan named a file that did not exist yet:\n%s", h.out.String())
	}
	assertUninstallAbsent(t, filepath.Join(dir, "host-identity.conf"))
	if !fileExists(late) || slices.Contains(report.Removed, late) || !slices.Contains(report.Kept, late) || !slices.Contains(report.Kept, dir) {
		t.Fatalf("removed = %q, kept = %q", report.Removed, report.Kept)
	}
}

// An installation that never ran under systemd (here detached) still clears
// product drop-ins left in the default unit directory by an earlier one: with
// no unit nothing runs with them. A product-named file that sets an
// ownership key is not taken for the product's and stays, as does any other.
func TestUninstallWithoutAUnitRemovesOnlyCleanProductDropIns(t *testing.T) {
	h, _ := systemdDropInFixture(t, map[string]string{
		"host-identity":    releasedHostIdentity,
		KillModeDropInName: "[Service]\nExecStart=\nExecStart=/srv/other/gpuworks serve\n",
		"override":         "[Service]\nNice=5\n",
	}, "host-identity")
	h.supervisedByNohup()
	dir := h.layout.UnitPath() + ".d"
	report, err := uninstallYes(h)
	if err != nil {
		t.Fatal(err)
	}
	assertUninstallAbsent(t, filepath.Join(dir, "host-identity.conf"))
	for _, name := range []string{KillModeDropInName, "override"} {
		path := filepath.Join(dir, name+".conf")
		if !fileExists(path) || !slices.Contains(report.Kept, path) || slices.Contains(report.Removed, path) {
			t.Errorf("%s: removed = %q, kept = %q", name, report.Removed, report.Kept)
		}
	}
	if !slices.Contains(report.Kept, dir) {
		t.Errorf("kept = %q, want the directory", report.Kept)
	}
}
