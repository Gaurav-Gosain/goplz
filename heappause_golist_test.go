package goplz

import (
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestHeapPauseGoList: in a pause no background work runs go list: not
// the listing of a new package, not the graph load of an importer check,
// and not the graph refresh that a completion starts. The completion
// itself still runs.
func TestHeapPauseGoList(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const p0 = "package p0\n\nfunc F() int { return 1 }\n"
	dir := writeTree(t, map[string]string{
		"go.mod":  "module example.com/m\n\ngo 1.22\n",
		"p0/p.go": p0,
		"p1/p.go": "package p1\n\nimport \"example.com/m/p0\"\n\nvar V int = p0.F()\n",
		"p2/p.go": "package p2\n\nfunc G() int { return 2 }\n",
	})
	f0, f2 := filepath.Join(dir, "p0", "p.go"), filepath.Join(dir, "p2", "p.go")
	shared := NewShared()
	var heap atomic.Uint64
	var reads atomic.Int64
	heap.Store(64 << 20)
	shared.heapSource = func() uint64 {
		v := heap.Load()
		reads.Add(1)
		return v
	}
	shared.heapEvery = 10 * time.Millisecond
	setHeap := func(v uint64) {
		heap.Store(v)
		r0 := reads.Load()
		deadline := time.Now().Add(5 * time.Second)
		for reads.Load() < r0+3 {
			if time.Now().After(deadline) {
				t.Fatalf("the daemon did not read its heap in the 5 s after it became %d MB", v>>20)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	var mu sync.Mutex
	var lists [][]string
	hook := func(_ string, args []string) {
		mu.Lock()
		lists = append(lists, slices.Clone(args))
		mu.Unlock()
	}
	old := onList.Swap(&hook)
	t.Cleanup(func() { onList.Store(old) })
	since := func(n int) [][]string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(lists[n:])
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(lists)
	}

	c := startServerWith(t, Config{Env: env, Shared: shared})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f0), "languageId": "go", "version": 1, "text": p0}})
	c.waitDiags(f0, func([]map[string]any) bool { return true })
	time.Sleep(2 * time.Second) // the index and the worker of the open end

	setHeap(3 << 30)
	n0 := count()
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f2), "languageId": "go", "version": 1, "text": "package p2\n\nfunc G() int { return 2 }\n"}})
	const edited = "package p0\n\nfunc F() string { return \"\" }\n\nvar _ = p\n"
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(f0), "version": 2}, "contentChanges": []any{map[string]any{"text": edited}}})
	c.notify("textDocument/didSave", map[string]any{"textDocument": map[string]any{"uri": pathURI(f0)}})
	time.Sleep(1500 * time.Millisecond)
	if got := since(n0); len(got) > 0 {
		t.Errorf("paused: background work ran go list %d times: %v", len(got), got)
	}

	// The save made the graph stale: a completion of a package name would
	// start a refresh.
	n1 := count()
	c.call("textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": pathURI(f0)}, "position": lspPos{4, 9}})
	time.Sleep(time.Second)
	for _, args := range since(n1) {
		if slices.ContainsFunc(args, func(a string) bool { return strings.HasSuffix(a, "...") }) {
			t.Errorf("paused: a graph load ran: go %s", strings.Join(args, " "))
		}
	}
}
