//go:build unix

package selfinstall

import (
	"os/exec"
	"syscall"
)

// setCredential makes c run as account, with no supplementary groups.
func setCredential(c *exec.Cmd, account ServiceAccount) {
	c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: account.UID, Gid: account.GID, Groups: []uint32{}}}
}
