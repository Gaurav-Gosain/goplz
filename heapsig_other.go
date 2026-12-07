//go:build !unix

package golsp

func heapOnSignal(path string, logf func(string, ...any)) {}
