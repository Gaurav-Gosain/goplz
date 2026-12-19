package goplz

import (
	"os"
	"testing"
	"time"
)

// TestPrefetchVendoredStd checks that prefetch resolves the imports of a
// package through its import map. net/http imports
// golang.org/x/net/http/httpguts as written, which resolves to the copy
// in the standard library's vendor directory; the workspace has a module
// package with the same path. A worker that waited on the module package
// ran out of order: every worker waited, and the realm never answered.
func TestPrefetchVendoredStd(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("GOFLAGS", "-mod=mod")
	dir := writeTree(t, map[string]string{
		"go.mod":                         "module example.com/m\n\ngo 1.22\n\nrequire golang.org/x/net v0.0.0\n\nreplace golang.org/x/net => ./xnet\n",
		"a/a.go":                         "package a\n\nimport (\n\t_ \"net/http\"\n\n\t_ \"golang.org/x/net/http/httpguts\"\n)\n",
		"xnet/go.mod":                    "module golang.org/x/net\n\ngo 1.22\n",
		"xnet/http/httpguts/httpguts.go": "package httpguts\n\n// Fake is only in the module copy.\nfunc Fake() {}\n",
	})
	old := prefetchWorkers
	prefetchWorkers = 1
	defer func() { prefetchWorkers = old }()
	r := newRealm(os.Environ(), "")
	r.mu.Lock()
	defer r.mu.Unlock()
	paths := []string{"net/http", "golang.org/x/net/http/httpguts"}
	r.ensure(dir+"/a", paths)
	done := make(chan struct{})
	go func() {
		r.prefetch(paths)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("prefetch did not end: its workers wait on each other")
	}
	h, err := r.load(dir+"/a", "net/http", map[string]bool{})
	if h == nil {
		t.Fatalf("net/http does not load after prefetch: %v", err)
	}
	for _, p := range h.Imports() {
		if p.Name() == "httpguts" && p.Path() != "vendor/golang.org/x/net/http/httpguts" {
			t.Errorf("net/http imports %s: want the vendored copy", p.Path())
		}
	}
}
