//go:build unix

package goplz

import (
	"os"
	"os/exec"
	"syscall"
)

// setPgid puts cmd in its own process group without setting cmd.Cancel,
// for commands created with exec.Command rather than exec.CommandContext.
func setPgid(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// setProcGroup puts a context-cancelled worker command in its own process
// group so cancelling its context kills the worker and any go command it
// started.
func setProcGroup(cmd *exec.Cmd) {
	setPgid(cmd)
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
