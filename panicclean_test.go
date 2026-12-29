package goplz

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestCheckPanicUnlocks: a panic in a background check ends the session
// and leaves the shared realm unlocked: other sessions and large checks
// still take it.
func TestCheckPanicUnlocks(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const aSrc = "package a\n\nimport \"example.com/m/b\"\n\nvar X = b.B()\n"
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "a/a.go": aSrc, "b/b.go": "package b\n\nfunc B() int { return 1 }\n"})
	aFile := filepath.Join(dir, "a", "a.go")
	var once atomic.Bool
	hook := func(files int, start bool) {
		if start && once.CompareAndSwap(false, true) {
			panic("check")
		}
	}
	old := onCheck.Swap(&hook)
	t.Cleanup(func() { onCheck.Store(old) })
	shared := NewShared()
	c := startServerWith(t, Config{Env: env, Shared: shared, Worker: noWorker, Indexer: noIndexer})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aSrc}})
	select {
	case <-c.gone:
	case <-time.After(30 * time.Second):
		t.Fatalf("the session did not end 30 s after a panic in its check (panicked: %v)\n%s", once.Load(), goroutines())
	}
	shared.mu.Lock()
	defer shared.mu.Unlock()
	if len(shared.realms) == 0 {
		t.Fatal("no shared realm")
	}
	for k, r := range shared.realms {
		if !r.mu.TryLock() {
			t.Errorf("after the panic the realm %q stays locked", strings.ReplaceAll(k, "\x00", " "))
			continue
		}
		r.mu.Unlock()
	}
}

// TestListPanicRelocks: a panic in the go list that a check runs with the
// realm unlocked gives the lock back to the check before it goes on: the
// caller's deferred unlock finds it held.
func TestListPanicRelocks(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": "package a\n\nimport \"example.com/m/b\"\n\nvar X = b.B()\n", "b/b.go": "package b\n\nfunc B() int { return 1 }\n"})
	meta, err := pkgFor(env, filepath.Join(dir, "a", "a.go"), "")
	if err != nil {
		t.Fatal(err)
	}
	oldRetry := ListRetry
	t.Cleanup(func() { ListRetry = oldRetry })
	ListRetry = func(d string, _ []string, _ string) string {
		if strings.HasPrefix(d, dir) {
			panic("go list")
		}
		return ""
	}
	r := newRealm(env, "")
	panicked := func() (p any) {
		defer func() { p = recover() }()
		r.mu.Lock()
		defer r.mu.Unlock()
		check(r, meta, func(p string) ([]byte, bool) {
			b, err := os.ReadFile(p)
			return b, err == nil
		}, nil, false)
		return nil
	}()
	if panicked == nil {
		t.Fatal("the go list did not panic")
	}
	if !r.mu.TryLock() {
		t.Fatal("after the panic the realm stays locked")
	}
	r.mu.Unlock()
}

// TestQueryPanicKeepsSession: a failed read-only query must not take the
// editor's session away. The next query must rebuild the check and answer.
func TestQueryPanicKeepsSession(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a.go":   "package m\n\nvar Value = 1\n",
	})
	file := filepath.Join(dir, "a.go")
	var once atomic.Bool
	hook := func(files int, start bool) {
		if start && once.CompareAndSwap(false, true) {
			panic("query check")
		}
	}
	old := onCheck.Swap(&hook)
	t.Cleanup(func() { onCheck.Store(old) })
	shared := NewShared()
	c := startServerWith(t, Config{Env: env, Shared: shared, Worker: noWorker, Indexer: noIndexer})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	params := map[string]any{
		"textDocument": map[string]any{"uri": pathURI(file)},
		"position":     map[string]any{"line": 2, "character": 5},
	}
	err := c.callErr("textDocument/hover", params)
	if !strings.Contains(err, "internal error") || !once.Load() {
		t.Fatalf("query did not report its induced panic: %q", err)
	}
	select {
	case <-c.gone:
		t.Fatal("the failed read-only query ended the session")
	case <-time.After(100 * time.Millisecond):
	}
	var discarded *realm
	shared.mu.Lock()
	for _, r := range shared.realms {
		if !r.isStale() {
			t.Error("the failed query left its shared realm current")
		}
		discarded = r
	}
	shared.mu.Unlock()
	if discarded == nil {
		t.Fatal("the failed query did not create a realm")
	}
	answer := c.call("textDocument/hover", params)
	if !strings.Contains(string(answer), "Value") {
		t.Fatalf("the next hover did not answer from rebuilt state: %s", answer)
	}
	shared.mu.Lock()
	defer shared.mu.Unlock()
	for _, r := range shared.realms {
		if r == discarded || r.isStale() {
			t.Error("the next query reused the failed query's realm")
		}
	}
}
