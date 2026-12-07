//go:build !unix

package goplz

func heapOnSignal(path string, logf func(string, ...any)) {}
