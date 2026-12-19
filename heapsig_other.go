//go:build !unix

package goplz

import "os"

// dumpSignal stops a process; without SIGQUIT there is no stack dump.
var dumpSignal os.Signal = os.Kill

func heapOnSignal(path string, logf func(string, ...any)) {}
