package goplz

import (
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func noWorker(CheckRequest) (CheckResult, error) { return CheckResult{}, nil }
func noIndexer(IndexRequest) ([]*Index, error)   { return nil, nil }

func endInput(t *testing.T, c *client) {
	t.Helper()
	_ = c.w.w.(io.Closer).Close()
	select {
	case <-c.gone:
	case <-time.After(10 * time.Second):
		t.Fatalf("the session did not end 10 s after its input closed\n%s", goroutines())
	}
}

// TestDaemonCheckBound: the background checks of a daemon's sessions run
// within one bound: a check of 200 files or more runs alone, smaller ones
// two at a time. Six sessions on six roots open a file of a 210-file
// package at once; the checks that run at once, by their weight, never
// pass the bound.
func TestDaemonCheckBound(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	tree := map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n"}
	for i := range 210 {
		tree[fmt.Sprintf("big/f%03d.go", i)] = fmt.Sprintf("package big\n\nfunc F%d() int { return %d }\n", i, i)
	}
	var mu sync.Mutex
	var cur, peak, checks int
	hook := func(files int, start bool) {
		w := 1
		if files >= 200 {
			w = 2
		}
		mu.Lock()
		if start {
			cur += w
			peak = max(peak, cur)
			checks++
		} else {
			cur -= w
		}
		mu.Unlock()
		if start {
			time.Sleep(200 * time.Millisecond) // a check long enough to meet the others
		}
	}
	old := onCheck.Swap(&hook)
	t.Cleanup(func() { onCheck.Store(old) })

	shared := NewShared()
	for range 6 {
		dir := writeTree(t, tree)
		c := startServerWith(t, Config{Env: env, Shared: shared, Worker: noWorker, Indexer: noIndexer})
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		c.notify("initialized", map[string]any{})
		f := filepath.Join(dir, "big", "f000.go")
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": tree["big/f000.go"]}})
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		mu.Lock()
		n := checks
		mu.Unlock()
		if n >= 6 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d checks in 2 minutes, want 6\n%s", n, goroutines())
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Logf("%d checks, peak weight %d", checks, peak)
	if peak > bgCapWant {
		t.Errorf("checks of weight %d ran at once, want at most %d", peak, bgCapWant)
	}
}

// bgCapWant is the bound that TestDaemonCheckBound wants.
const bgCapWant = 2

// TestDaemonWorkAfterExit: a worker run that waits for a slot does not
// start when its session ends in the wait.
func TestDaemonWorkAfterExit(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package p\n\nfunc F() int { return 1 }\n"
	shared := NewShared()
	hold := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)
	entered := make(chan struct{}, 10)
	blocks := func(CheckRequest) (CheckResult, error) {
		entered <- struct{}{}
		<-hold
		return CheckResult{}, nil
	}
	open := func(c *client) {
		dir := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "p/p.go": src})
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		c.notify("initialized", map[string]any{})
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(filepath.Join(dir, "p", "p.go")), "languageId": "go", "version": 1, "text": src}})
	}
	for i := range 2 {
		open(startServerWith(t, Config{Env: env, Shared: shared, Worker: blocks, Indexer: noIndexer}))
		select {
		case <-entered:
		case <-time.After(30 * time.Second):
			t.Fatalf("worker %d did not start\n%s", i, goroutines())
		}
	}
	var late atomic.Bool
	c := startServerWith(t, Config{Env: env, Shared: shared, Indexer: noIndexer, Worker: func(CheckRequest) (CheckResult, error) {
		late.Store(true)
		return CheckResult{}, nil
	}})
	open(c)
	time.Sleep(time.Second) // its worker run waits for a slot
	endInput(t, c)
	release()
	time.Sleep(time.Second)
	if late.Load() {
		t.Error("the worker of a session that ended while it waited for a slot ran")
	}
}

// TestDaemonWorkerPanic: a worker run that panics gives its slot back:
// after two panics, the worker of a third session runs.
func TestDaemonWorkerPanic(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package p\n\nfunc F() int { return 1 }\n"
	shared := NewShared()
	var panics atomic.Int32
	ran := make(chan struct{}, 1)
	open := func(w func(CheckRequest) (CheckResult, error)) {
		dir := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "p/p.go": src})
		c := startServerWith(t, Config{Env: env, Shared: shared, Worker: w, Indexer: noIndexer})
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		c.notify("initialized", map[string]any{})
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(filepath.Join(dir, "p", "p.go")), "languageId": "go", "version": 1, "text": src}})
	}
	for range 2 {
		open(func(CheckRequest) (CheckResult, error) { panics.Add(1); panic("worker") })
	}
	deadline := time.Now().Add(30 * time.Second)
	for panics.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("%d worker panics in 30 s, want 2", panics.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
	open(func(CheckRequest) (CheckResult, error) {
		select {
		case ran <- struct{}{}:
		default:
		}
		return CheckResult{}, nil
	})
	select {
	case <-ran:
	case <-time.After(30 * time.Second):
		t.Fatalf("the worker of a third session did not run 30 s after two panics\n%s", goroutines())
	}
}

// TestDaemonWorkerMerge: a request for a worker run of a package that
// comes while a run of it is in flight makes the result of that run old:
// it publishes nothing, and the run after it publishes.
func TestDaemonWorkerMerge(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package p\n\nfunc F() int { return 1 }\n"
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "p/a.go": src, "p/q.go": "package p\n\nvar Q = 1\n"})
	fa, fq := filepath.Join(dir, "p", "a.go"), filepath.Join(dir, "p", "q.go")
	var calls atomic.Int32
	hold := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)
	worker := func(r CheckRequest) (CheckResult, error) {
		msg := "new"
		if calls.Add(1) == 1 {
			<-hold
			msg = "old"
		}
		return CheckResult{Diags: []diag{{File: fq, Line: 3, Col: 5, Msg: msg, Source: "compiler"}}}, nil
	}
	c := startServerWith(t, Config{Env: env, Worker: worker, Indexer: noIndexer})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(fa), "languageId": "go", "version": 1, "text": src}})
	deadline := time.Now().Add(30 * time.Second)
	for calls.Load() < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("no worker run in 30 s\n%s", goroutines())
		}
		time.Sleep(20 * time.Millisecond)
	}
	c.notify("textDocument/didSave", map[string]any{"textDocument": map[string]any{"uri": pathURI(fa)}})
	time.Sleep(time.Second) // the save asks for a run while the first one runs
	release()
	msgs := func() []string {
		c.mu.Lock()
		defer c.mu.Unlock()
		var out []string
		for _, ds := range c.history[fq] {
			for _, d := range ds {
				out = append(out, fmt.Sprint(d["message"]))
			}
		}
		return out
	}
	for !slices.Contains(msgs(), "new") {
		if time.Now().After(deadline.Add(30 * time.Second)) {
			t.Fatalf("no result of the second run: %v\n%s", msgs(), goroutines())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := msgs(); slices.Contains(got, "old") {
		t.Errorf("the run that a later request made old published: %s", strings.Join(got, ", "))
	}
}
