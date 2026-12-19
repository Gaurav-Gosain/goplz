package goplz

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A package that imports unsafe and is the first package prefetch checks
// must not wait on itself. A map lookup of "unsafe", which is never a
// node, read as node 0: the node waited on its own done channel, every
// worker slept, and the index worker died with "all goroutines are asleep"
// on tuios and go2mlir.
func TestPrefetchUnsafeImport(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	src := "package s\n\nimport \"unsafe\"\n\nfunc S() uintptr { return unsafe.Sizeof(0) }\n"
	if err := os.WriteFile(filepath.Join(dir, "s.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	r := newRealm(os.Environ(), "")
	r.mu.Lock()
	defer r.mu.Unlock()
	r.exports["example.com/s"] = listed{Dir: dir, Name: "s", GoFiles: []string{"s.go"}, Imports: []string{"unsafe"}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.prefetch([]string{"example.com/s"})
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("prefetch of a package that imports unsafe did not end")
	}
	if p, err := r.load(dir, "example.com/s", map[string]bool{}); p == nil || p.Scope().Lookup("S") == nil {
		t.Errorf("example.com/s does not load after prefetch: %v, %v", p, err)
	}
}
