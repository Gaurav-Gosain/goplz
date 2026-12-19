package goplz

import (
	"os"
	"path/filepath"
	"testing"
)

// A dependency checked with its function bodies emptied still goes to the
// export cache: an import used only in a body, init and a generic function
// give no hard error.
func TestPrefetchEmptiedBodiesCache(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	src := "package s\n\nimport \"strings\"\n\nfunc init() { _ = strings.ToUpper(\"x\") }\n\nfunc Map[T any](xs []T, f func(T) T) []T {\n\tfor i := range xs {\n\t\txs[i] = f(xs[i])\n\t}\n\treturn xs\n}\n\nfunc Up(s string) string { return strings.ToUpper(s) }\n"
	if err := os.WriteFile(filepath.Join(dir, "s.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	r := newRealm(os.Environ(), "")
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensure(wd, []string{"strings"})
	r.exports["example.com/s"] = listed{Dir: dir, Name: "s", GoFiles: []string{"s.go"}, Imports: []string{"strings"}}
	r.prefetch([]string{"example.com/s"})
	if r.exports["example.com/s"].Export == "" {
		t.Fatal("example.com/s did not go to the export cache")
	}
	p, err := r.load(dir, "example.com/s", map[string]bool{})
	if err != nil || p.Scope().Lookup("Map") == nil || p.Scope().Lookup("Up") == nil {
		t.Fatalf("example.com/s from the cache: %v, %v", p, err)
	}
}
