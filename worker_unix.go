//go:build unix

package goplz

import (
	"os"
	"os/exec"
	"syscall"
)

// setProcGroup puts a worker command in its own process group so cancelling
// its context kills the worker and any go command it started.
func setProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return killProcGroup(cmd.Process)
	}
}

func signalProcGroup(p *os.Process, sig os.Signal) error {
	if p == nil {
		return nil
	}
	if s, ok := sig.(syscall.Signal); ok {
		return syscall.Kill(-p.Pid, s)
	}
	return p.Signal(sig)
}

func killProcGroup(p *os.Process) error {
	if p == nil {
		return nil
	}
	return syscall.Kill(-p.Pid, syscall.SIGKILL)
}
