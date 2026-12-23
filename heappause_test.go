package goplz

import (
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestHeapPause: over the heap cap the daemon pauses background work: an
// open, an edit, a save or a close starts no check and no worker, and
// publishes nothing; a hover still gets its answer. A heap between the
// resume mark and the cap keeps the pause. Under the resume mark each
// live session reloads once: the diagnostics of a file closed in the pause
// go, and each open package runs the worker once, without another edit.
// A session that ended in the pause does nothing. A second pause works
// the same way.
func TestHeapPause(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const p0 = "package p0\n\nfunc F() int { return 1 }\n"
	const p2 = "package p2\n\nfunc G() int { return 2 }\n"
	const p3 = "package p3\n\nvar X int = \"s\"\n"
	dir := writeTree(t, map[string]string{
		"go.mod":  "module example.com/m\n\ngo 1.22\n",
		"p0/p.go": p0,
		"p1/p.go": "package p1\n\nimport \"example.com/m/p0\"\n\nvar V int = p0.F()\n",
		"p2/p.go": p2,
		"p3/p.go": p3,
	})
	f0, f2, f3 := filepath.Join(dir, "p0", "p.go"), filepath.Join(dir, "p2", "p.go"), filepath.Join(dir, "p3", "p.go")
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
	// setHeap returns after the daemon read the new value and acted on it.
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

	// Worker runs by session and package.
	var mu sync.Mutex
	runs := map[string]map[string]int{}
	worker := func(name string) func(CheckRequest) (CheckResult, error) {
		return func(r CheckRequest) (CheckResult, error) {
			mu.Lock()
			if runs[name] == nil {
				runs[name] = map[string]int{}
			}
			for _, m := range r.Pkgs {
				runs[name][m.Path]++
			}
			mu.Unlock()
			return RunCheck(r)
		}
	}
	mark := func() map[string]map[string]int {
		mu.Lock()
		defer mu.Unlock()
		m := map[string]map[string]int{}
		for n, r := range runs {
			m[n] = maps.Clone(r)
		}
		return m
	}
	since := func(before map[string]map[string]int, name string) map[string]int {
		d := map[string]int{}
		for p, n := range mark()[name] {
			if k := n - before[name][p]; k > 0 {
				d[p] = k
			}
		}
		return d
	}
	start := func(name string) *client {
		c := startServerWith(t, Config{Env: env, Shared: shared, Worker: worker(name)})
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		c.notify("initialized", map[string]any{})
		return c
	}
	open := func(c *client, f, text string) {
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": text}})
	}
	change := func(c *client, f string, v int, text string) {
		c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "version": v}, "contentChanges": []any{map[string]any{"text": text}}})
	}
	diags := func(c *client) string {
		c.mu.Lock()
		defer c.mu.Unlock()
		return fmt.Sprint(c.diags)
	}
	has := func(c *client, f string) (published bool, n int) {
		c.mu.Lock()
		defer c.mu.Unlock()
		d, ok := c.diags[f]
		return ok, len(d)
	}
	waitFor := func(what string, ok func() bool) {
		deadline := time.Now().Add(time.Minute)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("%s: not there a minute later\n%s", what, goroutines())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	want := func(when string, before map[string]map[string]int, w map[string]map[string]int) {
		t.Helper()
		for _, n := range []string{"a", "b", "gone"} {
			if got := since(before, n); !maps.Equal(got, w[n]) {
				t.Errorf("%s: session %s ran the worker for %v; want %v", when, n, got, w[n])
			}
		}
	}

	a, b, gone := start("a"), start("b"), start("gone")
	open(b, f2, p2)
	open(b, f3, p3)
	waitFor("the error of p3", func() bool { _, n := has(b, f3); return n > 0 })
	time.Sleep(2 * time.Second) // the worker runs of the opens end

	setHeap(3 << 30)
	before, da, db := mark(), diags(a), diags(b)
	open(a, f0, p0)
	// A changed declaration: p1, closed, no longer type checks.
	change(a, f0, 2, "package p0\n\nfunc F() string { return \"\" }\n")
	a.notify("textDocument/didSave", map[string]any{"textDocument": map[string]any{"uri": pathURI(f0)}})
	b.notify("textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": pathURI(f3)}})
	open(gone, f2, p2)
	time.Sleep(1500 * time.Millisecond)
	setHeap(1800 << 20) // under the cap, over the resume mark
	change(a, f0, 3, "package p0\n\nfunc F() bool { return true }\n")
	time.Sleep(1500 * time.Millisecond)
	if diags(a) != da || diags(b) != db {
		t.Errorf("paused: diagnostics published:\n%s\n%s\nwant still\n%s\n%s", diags(a), diags(b), da, db)
	}
	want("paused", before, nil)
	if h := a.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(f0)}, "position": lspPos{2, 5}}); len(h) == 0 || string(h) == "null" {
		t.Errorf("paused: hover gave %s, want an answer", h)
	}
	// End the session; the cleanup's exit then goes to a closed pipe.
	_ = gone.w.w.(io.Closer).Close()
	select {
	case <-gone.gone:
	case <-time.After(10 * time.Second):
		t.Fatalf("the session did not end 10 s after its input closed\n%s", goroutines())
	}

	setHeap(64 << 20) // no edit after this
	waitFor("the diagnostics of the open p0", func() bool { ok, _ := has(a, f0); return ok })
	waitFor("the clear of the closed p3", func() bool { _, n := has(b, f3); return n == 0 })
	time.Sleep(2 * time.Second) // the worker runs of the reload end
	want("resumed", before, map[string]map[string]int{"a": {"example.com/m/p0": 1}, "b": {"example.com/m/p2": 1}})

	before = mark()
	setHeap(3 << 30)
	change(a, f0, 4, p0)
	time.Sleep(1500 * time.Millisecond)
	want("paused again", before, nil)
	setHeap(64 << 20)
	time.Sleep(3 * time.Second)
	want("resumed again", before, map[string]map[string]int{"a": {"example.com/m/p0": 1}, "b": {"example.com/m/p2": 1}})
}
