//go:build !linux

package goplz

// dropPages is a no-op where MADV_DONTNEED may discard the contents of a
// shared mapping or is not available.
func dropPages([]byte) {}
