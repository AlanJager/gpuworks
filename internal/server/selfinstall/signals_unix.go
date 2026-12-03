//go:build unix

package selfinstall

import (
	"os/exec"
	"os/signal"
	"syscall"
)

// holdSignals ignores SIGHUP until the returned function puts its default
// back, so a closed terminal does not end the command while a
// stopped-service step changes the data. SIGINT and SIGTERM already only
// cancel the command's context (cli's cmdContext), and the steps run
// without it: the command waits for them and reports afterwards. A step's
// commands are in a process group of their own (ownProcessGroup), so the
// terminal's signals do not reach them either.
func holdSignals() func() {
	signal.Ignore(syscall.SIGHUP)
	return func() { signal.Reset(syscall.SIGHUP) }
}

// ownProcessGroup puts c in a process group of its own, so the terminal's
// SIGINT and SIGHUP do not reach it, and makes cancelling it send SIGTERM:
// the command forwards that to what it runs and stops at its next
// checkpoint, where SIGKILL would leave its work half done.
func ownProcessGroup(c *exec.Cmd) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.Setpgid = true
	c.Cancel = func() error { return c.Process.Signal(syscall.SIGTERM) }
}
