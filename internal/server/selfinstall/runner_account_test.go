//go:build unix

package selfinstall

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A command run as an account sees only the fixed environment and starts in
// the directory it names, whatever the caller's environment holds.
func TestExecRunnerRunsAnAccountCommandWithTheFixedEnvironment(t *testing.T) {
	t.Setenv("GPUWORKS_DQLITE_BIN", "/elsewhere/gpuworks-dqlite")
	t.Setenv("GPUWORKS_MASTER_SECRET", "caller-secret")
	dir := t.TempDir()
	self := ServiceAccount{Name: "self", UID: uint32(os.Geteuid()), GID: uint32(os.Getegid())}

	out, err := ExecRunner{}.Output(context.Background(), Command{
		Path: "/bin/sh", Args: []string{"-c", "pwd; env"}, Dir: dir, As: &self,
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(out, "\n")
	if got, _ := filepath.EvalSymlinks(lines[0]); got != mustEvalSymlinks(t, dir) {
		t.Fatalf("working directory = %q, want %q", lines[0], dir)
	}
	var env []string
	for _, line := range lines[1:] {
		// The shell adds its own bookkeeping variables.
		if name, _, _ := strings.Cut(line, "="); name == "PWD" || name == "SHLVL" || name == "_" || name == "OLDPWD" {
			continue
		}
		env = append(env, line)
	}
	slices.Sort(env)
	want := []string{"HOME=/", "LANG=C", "PATH=" + accountPath}
	if !slices.Equal(env, want) {
		t.Fatalf("environment = %q, want %q", env, want)
	}
}

// Not root and not the account: the command goes through sudo, naming the
// account by number so no name lookup can pick another user.
func TestExecRunnerRunsAnotherAccountThroughSudo(t *testing.T) {
	bin := t.TempDir()
	record := filepath.Join(t.TempDir(), "sudo-args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + record + "\n"
	if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	other := ServiceAccount{Name: "gpuworks", UID: 4242, GID: 4343}

	err := ExecRunner{Euid: func() int { return 1000 }}.Run(context.Background(), Command{
		Path: "/opt/gpuworks/server/gpuworks", Args: []string{"convert-sqlite", "--data-dir", "/opt/gpuworks/server/data"},
		Dir: t.TempDir(), As: &other,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(readFile(t, record))
	want := []string{"-u", "#4242", "-g", "#4343", "--", "env", "-i", "PATH=" + accountPath, "HOME=/", "LANG=C",
		"/opt/gpuworks/server/gpuworks", "convert-sqlite", "--data-dir", "/opt/gpuworks/server/data"}
	if !slices.Equal(got, want) {
		t.Fatalf("sudo args = %q, want %q", got, want)
	}
}

// The account is resolved from the unit's user and group: the uid of the
// service user, the gid of the service group the unit runs with.
func TestServiceAccountIsTheUnitsUserAndGroup(t *testing.T) {
	h := newHarness(t, t.TempDir())
	account, err := h.installer.serviceAccount(h.installer.unitConfig(DefaultServiceUser, ModeSystemd))
	if err != nil {
		t.Fatal(err)
	}
	if account.Name != DefaultServiceUser || strconv.Itoa(int(account.UID)) != strconv.Itoa(os.Getuid()) || int(account.GID) != os.Getegid() {
		t.Fatalf("account = %+v", account)
	}
	detached, err := h.installer.serviceAccount(h.installer.unitConfig("", ModeNohup))
	if err != nil {
		t.Fatal(err)
	}
	if detached.UID != 1000 {
		t.Fatalf("a detached service runs as whoever runs install (euid 1000): %+v", detached)
	}
}
