//go:build unix

package goplz

import (
	"os/exec"
	"syscall"
)

// setProcGroup puts a worker command in its own process group so cancelling
// its context kills the worker and any go command it started.
func setProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
