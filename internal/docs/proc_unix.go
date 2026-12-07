//go:build unix

package docs

import (
	"os/exec"
	"syscall"
)

// ownGroup starts the child in its own process group and makes cancellation
// kill the whole group, so nothing the child forked outlives the call.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
