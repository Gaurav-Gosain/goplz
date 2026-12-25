//go:build !unix

package goplz

import (
	"os"
	"os/exec"
)

func setProcGroup(cmd *exec.Cmd) {}

func signalProcGroup(p *os.Process, sig os.Signal) error {
	if p == nil {
		return nil
	}
	return p.Signal(sig)
}

func killProcGroup(p *os.Process) error {
	if p == nil {
		return nil
	}
	return p.Kill()
}
