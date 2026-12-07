//go:build unix

package golsp

import (
	"os"
	"syscall"
)

// mapFile maps a file read-only. heap reports a file read into memory
// instead (an empty file cannot be mapped).
func mapFile(path string) (data []byte, heap bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if fi.Size() == 0 {
		return []byte{}, true, nil
	}
	data, err = syscall.Mmap(int(f.Fd()), 0, int(fi.Size()), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		b, rerr := os.ReadFile(path)
		return b, true, rerr
	}
	return data, false, nil
}

func unmapFile(data []byte) { _ = syscall.Munmap(data) }
