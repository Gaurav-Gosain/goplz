package goplz

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestColdLoadNoCompile checks that the first answer runs no go list
// -export, which compiles every package that the build cache lacks, that
// it checks the dependencies from source in parallel, and that the next
// start reads them from the export cache, with no check from source.
func TestColdLoadNoCompile(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const aSrc = "package a\n\nimport (\n\t\"strings\"\n\n\t\"example.com/m/b\"\n)\n\nfunc A() string { return strings.ToUpper(b.B()) }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aSrc,
		"b/b.go": "package b\n\n// B says b.\nfunc B() string { return \"b\" }\n",
	})
	var mu sync.Mutex
	var exports []string
	hook := func(dir string, args []string) {
		if slices.Contains(args, "-export") {
			mu.Lock()
			exports = append(exports, strings.Join(args, " "))
			mu.Unlock()
		}
	}
	onList.Store(&hook)
	defer onList.Store(nil)
	aFile := filepath.Join(dir, "a", "a.go")
	// Each start has a Shared of its own: a new daemon. Its counters count
	// its own checks only, not the work that other tests leave running.
	hover := func() (string, int64, int64) {
		sh := NewShared()
		c := startServerWith(t, Config{Env: env, Shared: sh})
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aSrc}})
		var h struct {
			Contents struct{ Value string }
		}
		raw := c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": lspPos{8, 43}})
		_ = json.Unmarshal(raw, &h)
		c.call("shutdown", nil)
		_, checks, serial := realmCounters(sh)
		return h.Contents.Value, checks, serial
	}
	h, first, serial := hover()
	if !strings.Contains(h, "B() string") {
		t.Fatalf("first hover: %q", h)
	}
	if first == 0 {
		t.Errorf("the first start checked no dependency from source")
	}
	if serial != 0 {
		t.Errorf("the first start checked %d of %d dependencies one by one: want all in parallel (prefetch)", serial, first)
	}
	saves.Wait()
	h, n, _ := hover()
	if !strings.Contains(h, "B() string") {
		t.Fatalf("second hover: %q", h)
	}
	if n != 0 {
		t.Errorf("the second start checked %d dependencies from source (the first %d): want 0", n, first)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(exports) > 0 {
		t.Errorf("go list ran with -export: %s", exports[0])
	}
}

// TestExportCacheTrim checks that the export cache stays under its cap:
// the trim removes whole entries, the least recently used first, and old
// temporary files.
func TestExportCacheTrim(t *testing.T) {
	root := t.TempDir()
	exportCacheRoot, exportCacheMax = root, 1000
	defer func() { exportCacheRoot, exportCacheMax = "", 1<<30 }()
	now := time.Now()
	put := func(name string, size int, age time.Duration) string {
		p := filepath.Join(root, name[:2], name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return p
	}
	oldest := put("aaold.x", 400, 3*time.Hour)
	middle := put("bbmid.x", 400, 2*time.Hour)
	newest := put("ccnew.x", 400, time.Hour)
	tmp := put("dd.x.1.tmp", 10, 2*time.Hour)
	lastExportTrim.Store(0)
	trimExports(root)
	gone := func(p string) bool { _, err := os.Stat(p); return os.IsNotExist(err) }
	if !gone(oldest) || !gone(middle) || gone(newest) || !gone(tmp) {
		t.Errorf("after the trim: oldest gone %v, middle gone %v, newest gone %v, tmp gone %v; want true true false true",
			gone(oldest), gone(middle), gone(newest), gone(tmp))
	}
	// At most once an hour.
	again := put("eeagain.x", 2000, 0)
	trimExports(root)
	if gone(again) {
		t.Errorf("a second trim within the hour removed an entry")
	}
}
