//go:build !unix

package selfinstall

import "os/exec"

// setCredential is never reached here: these platforms have no root to drop
// from (os.Geteuid is -1), so execAs never takes the root branch.
func setCredential(*exec.Cmd, ServiceAccount) {}
