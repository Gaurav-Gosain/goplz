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

// TestHeapPauseGoWork: a background graph load of a go.work workspace
// runs two go lists (the modules, then the packages). A pause that comes
// while the first runs stops the second. After the resume a graph load
// runs whole.
func TestHeapPauseGoWork(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const aSrc = "package a\n\nvar _ = p\n"
	dir := writeTree(t, map[string]string{
		"go.work":   "go 1.22\n\nuse (\n\t./m1\n\t./m2\n)\n",
		"m1/go.mod": "module example.com/m1\n\ngo 1.22\n",
		"m1/a/a.go": aSrc,
		"m2/go.mod": "module example.com/m2\n\ngo 1.22\n",
		"m2/p/p.go": "package p\n\nfunc P() int { return 1 }\n",
	})
	aFile := filepath.Join(dir, "m1", "a", "a.go")
	shared := NewShared()
	var heap atomic.Uint64
	heap.Store(64 << 20)
	shared.heapSource = heap.Load
	shared.heapEvery = 10 * time.Millisecond
	waitPaused := func(want bool) bool {
		deadline := time.Now().Add(5 * time.Second)
		for shared.heap.paused.Load() != want {
			if time.Now().After(deadline) {
				return false
			}
			time.Sleep(5 * time.Millisecond)
		}
		return true
	}
	var mu sync.Mutex
	var inPause [][]string
	var pausedOK atomic.Bool
	hook := func(d string, args []string) {
		if !strings.HasPrefix(d, dir) {
			return // another test's command
		}
		if slices.Contains(args, "-m") {
			// The pause comes while the module listing runs.
			heap.Store(3 << 30)
			pausedOK.Store(waitPaused(true))
			return
		}
		if shared.heap.paused.Load() {
			mu.Lock()
			inPause = append(inPause, slices.Clone(args))
			mu.Unlock()
		}
	}
	old := onList.Swap(&hook)
	t.Cleanup(func() { onList.Store(old) })
	refreshing := func() bool {
		si := shared.idx
		si.mu.Lock()
		defer si.mu.Unlock()
		return len(si.refresh) > 0
	}
	graphs := func() int {
		si := shared.idx
		si.mu.Lock()
		defer si.mu.Unlock()
		return len(si.graphs)
	}
	waitRefresh := func(what string) {
		deadline := time.Now().Add(time.Minute)
		for refreshing() {
			if time.Now().After(deadline) {
				t.Fatalf("%s: the graph refresh did not end in a minute\n%s", what, goroutines())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	c := startServerWith(t, Config{Env: env, Shared: shared, Indexer: noIndexerHeap})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aSrc}})
	complete := func() {
		c.call("textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": lspPos{2, 9}})
	}
	complete() // starts the refresh of the cold graph
	time.Sleep(100 * time.Millisecond)
	waitRefresh("paused")
	if !pausedOK.Load() {
		t.Fatal("the daemon did not pause in the module listing")
	}
	mu.Lock()
	got := slices.Clone(inPause)
	mu.Unlock()
	for _, args := range got {
		t.Errorf("paused: go %s started", strings.Join(args, " "))
	}

	onList.Store(old)
	heap.Store(64 << 20)
	if !waitPaused(false) {
		t.Fatal("the daemon did not resume")
	}
	complete()
	time.Sleep(100 * time.Millisecond)
	waitRefresh("resumed")
	if graphs() == 0 {
		t.Error("resumed: no workspace graph after the refresh")
	}
}

func noIndexerHeap(IndexRequest) ([]*Index, error) { return nil, nil }
