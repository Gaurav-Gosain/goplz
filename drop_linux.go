package goplz

import "syscall"

// dropPages removes the pages of a read-only shared file mapping from the
// process. The mapping stays valid: the next read maps the pages again
// from the page cache, without reading the disk.
func dropPages(data []byte) { _ = syscall.Madvise(data, syscall.MADV_DONTNEED) }
