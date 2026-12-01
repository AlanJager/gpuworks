package selfinstall

import (
	"context"
	"io"
	"os/exec"
	"strconv"
)

// ServiceAccount is the user and group the service runs as: what a
// stopped-service step's work runs as, so that the files it creates belong to
// the service from the start.
type ServiceAccount struct {
	Name string
	UID  uint32
	GID  uint32
}

// accountPath is the PATH a command run as an account sees.
const accountPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// accountEnv is the whole environment of a command run as an account. It is
// fixed, so a command run by root directly and one run through sudo see the
// same environment, and nothing of the caller's (a GPUWORKS_DQLITE_BIN, a
// secret) reaches it.
func accountEnv() []string {
	return []string{"PATH=" + accountPath, "HOME=/", "LANG=C"}
}

// execAs runs cmd as cmd.As: directly when this process already is that
// account, with the process credentials when it is root, and otherwise
// through sudo naming the account by number. Supplementary groups are empty.
func (r ExecRunner) execAs(ctx context.Context, cmd Command, stdout, stderr io.Writer) error {
	as := *cmd.As
	path, args := cmd.Path, cmd.Args
	euid := r.euid()
	var c *exec.Cmd
	switch {
	case euid == int(as.UID):
		c = exec.CommandContext(ctx, path, args...)
	case euid == 0:
		c = exec.CommandContext(ctx, path, args...)
		setCredential(c, as)
	default:
		sudoArgs := []string{"-u", "#" + strconv.FormatUint(uint64(as.UID), 10), "-g", "#" + strconv.FormatUint(uint64(as.GID), 10), "--", path}
		c = exec.CommandContext(ctx, "sudo", append(sudoArgs, args...)...)
	}
	c.Dir = cmd.Dir
	c.Env = accountEnv()
	c.Stdin = cmd.Stdin
	c.Stdout = stdout
	c.Stderr = stderr
	return c.Run()
}
