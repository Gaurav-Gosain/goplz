package goplz

import (
	"os"
	"testing"
)

// A dependency that prefetch checked from source and wrote to the export
// cache is not kept: a check reads it back from the cache, lazily. Keeping
// the source-checked packages made the daemon peak 80 MB higher on tuios.
func TestPrefetchDropsCachedPackages(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	wd, _ := os.Getwd()
	r := newRealm(os.Environ(), "")
	r.mu.Lock()
	defer r.mu.Unlock()
	const p = "container/list"
	r.ensure(wd, []string{p})
	r.prefetch([]string{p})
	if r.exports[p].Export == "" {
		t.Fatalf("%s has no export cache entry after prefetch", p)
	}
	if r.read[p] {
		t.Errorf("prefetch kept the source-checked %s", p)
	}
	pkg, err := r.load(wd, p, map[string]bool{})
	if err != nil || pkg == nil || pkg.Scope().Lookup("List") == nil {
		t.Fatalf("load of %s after prefetch: %v, %v", p, pkg, err)
	}
}
