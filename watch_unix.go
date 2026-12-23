//go:build unix

package goplz

import (
	"os"
	"syscall"
)

// openNoBlock opens path for reading without waiting for a writer (a file
// that turned into a FIFO after its stat).
func openNoBlock(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
