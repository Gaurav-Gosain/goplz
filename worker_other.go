//go:build !unix

package goplz

import "os/exec"

func setProcGroup(cmd *exec.Cmd) {}
