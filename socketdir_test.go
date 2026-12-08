package goplz

import (
	"fmt"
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
	// A runtime directory that fits stays; TMPDIR itself may be too long.
	short := t.TempDir()
	want := filepath.Join(short, fmt.Sprintf("goplz-%d", os.Getuid()))
	if len(want)+len("/lsp-0123456789abcdef.sock") > maxSocketPath {
		short = "/tmp"
		want = filepath.Join("/tmp", fmt.Sprintf("goplz-%d", os.Getuid()))
	}
	t.Setenv("XDG_RUNTIME_DIR", short)
	if dir, _ := SocketDir(); dir != want {
		t.Errorf("socket dir %s, want %s", dir, want)
	}
}
