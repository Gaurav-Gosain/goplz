package goplz

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// TestIdleSessionNoBackground: a session with no client request for the
// idle time runs no background work: a worker run that a timer starts
// after it does not run. The next request brings the work back.
func TestIdleSessionNoBackground(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package a\n\nfunc F() int {\n\treturn 1\n}\n"
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "a/a.go": src})
	aFile := filepath.Join(dir, "a", "a.go")
	var runs atomic.Int32
	worker := func(CheckRequest) (CheckResult, error) {
		runs.Add(1)
		return CheckResult{}, nil
	}
	c := startServerWith(t, Config{Env: env, Worker: worker, Indexer: noIndexer, idleAfter: time.Second})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": src}})
	symbols := func() {
		c.call("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
	}
	// Requests keep the session active until the first worker run.
	deadline := time.Now().Add(30 * time.Second)
	for runs.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no worker run in 30 s of requests\n%s", goroutines())
		}
		symbols()
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	// An edit inside a body starts the worker 2 s later: the session is
	// idle by then.
	before := runs.Load()
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": "package a\n\nfunc F() int {\n\treturn 2\n}\n"}}})
	time.Sleep(4 * time.Second)
	if n := runs.Load() - before; n != 0 {
		t.Errorf("%d worker runs in an idle session, want 0", n)
	}
	symbols() // a request: the session is active again
	deadline = time.Now().Add(15 * time.Second)
	for runs.Load() == before {
		if time.Now().After(deadline) {
			t.Fatalf("no worker run 15 s after a request ended the idle time\n%s", goroutines())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestIdleWakeRace: a request comes while a background job of an idle
// session has found it idle and not yet recorded the skipped work. The
// request still brings the work back: one request is enough.
func TestIdleWakeRace(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package a\n\nfunc F() int {\n\treturn 1\n}\n"
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "a/a.go": src})
	aFile := filepath.Join(dir, "a", "a.go")
	var runs atomic.Int32
	worker := func(CheckRequest) (CheckResult, error) {
		runs.Add(1)
		return CheckResult{}, nil
	}
	c := startServerWith(t, Config{Env: env, Worker: worker, Indexer: noIndexer, idleAfter: time.Second})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": src}})
	symbols := func() {
		c.call("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
	}
	deadline := time.Now().Add(30 * time.Second)
	for runs.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no worker run in 30 s of requests\n%s", goroutines())
		}
		symbols()
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	decided := make(chan struct{})
	woke := make(chan struct{})
	var first atomic.Bool
	hook := func() {
		if first.CompareAndSwap(false, true) {
			close(decided)
			// Until the request is done; a session that orders the two
			// makes the request wait, and then this ends it.
			select {
			case <-woke:
			case <-time.After(2 * time.Second):
			}
		}
	}
	old := onIdleSkip.Swap(&hook)
	t.Cleanup(func() { onIdleSkip.Store(old) })
	before := runs.Load()
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": "package a\n\nfunc F() int {\n\treturn 2\n}\n"}}})
	select {
	case <-decided:
	case <-time.After(15 * time.Second):
		t.Fatalf("the session did not find itself idle in 15 s\n%s", goroutines())
	}
	go func() {
		symbols() // the one request
		close(woke)
	}()
	deadline = time.Now().Add(15 * time.Second)
	for runs.Load() == before {
		if time.Now().After(deadline) {
			t.Fatalf("no worker run 15 s after one request ended the idle time\n%s", goroutines())
		}
		time.Sleep(50 * time.Millisecond)
	}
}
