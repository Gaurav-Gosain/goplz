package goplz

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A runtime directory too long for a socket path gives way to /tmp.
func TestSocketDirLongPath(t *testing.T) {
	long := filepath.Join(t.TempDir(), strings.Repeat("d", 100))
	if err := os.MkdirAll(long, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", long)
	dir, err := SocketDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dir, "/tmp/goplz-") {
		t.Errorf("socket dir %s, want one under /tmp", dir)
	}
	if n := len(filepath.Join(dir, "lsp-0123456789abcdef.sock")); n > maxSocketPath {
		t.Errorf("socket path is %d bytes", n)
	}
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	if dir, _ := SocketDir(); strings.HasPrefix(dir, "/tmp/goplz-") && !strings.HasPrefix(os.Getenv("XDG_RUNTIME_DIR"), "/tmp") {
		t.Errorf("short runtime dir not used: %s", dir)
	}
}
