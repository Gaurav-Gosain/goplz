package goplz

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestEditDuringCheck: an edit inside a function body comes while a
// background check of the old text runs. The old check is not published
// and not kept for the session: the file gets the diagnostics of the new
// text, also from the diagnosis after the edit. Then the same with a
// check that the diagnosis finds kept: an edit after its plan makes it
// old too.
func TestEditDuringCheck(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const bad = "package a\n\nfunc F() int {\n\treturn \"s\"\n}\n"
	const good = "package a\n\nfunc F() int {\n\treturn 1\n}\n"
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "a/a.go": bad})
	aFile := filepath.Join(dir, "a", "a.go")
	held := make(chan struct{})
	hold := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)
	var first atomic.Bool
	hook := func(files int, start bool) {
		if start && first.CompareAndSwap(false, true) {
			close(held)
			<-hold
		}
	}
	old := onCheck.Swap(&hook)
	t.Cleanup(func() { onCheck.Store(old) })
	c := startServerWith(t, Config{Env: env, Worker: noWorker, Indexer: noIndexer})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": bad}})
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatalf("no check of a.go in 30 s\n%s", goroutines())
	}
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": good}}})
	// A request after the edit: the edit is in when it answers.
	c.call("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
	release()
	c.waitDiags(aFile, func(d []map[string]any) bool { return len(d) == 0 })
	time.Sleep(2 * time.Second) // the diagnosis after the edit
	staleSince(t, c, aFile, 0, "after an edit during a check")

	// A kept check: the bad text again gets its check from the cache.
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 3},
		"contentChanges": []any{map[string]any{"text": bad}}})
	c.waitDiags(aFile, func(d []map[string]any) bool { return len(d) > 0 })
	time.Sleep(time.Second) // the worker run of the edit
	planned := make(chan struct{})
	hold2 := make(chan struct{})
	var once2 sync.Once
	release2 := func() { once2.Do(func() { close(hold2) }) }
	t.Cleanup(release2)
	var armed atomic.Bool
	armed.Store(true)
	ph := func(p string) {
		if p == aFile && armed.CompareAndSwap(true, false) {
			close(planned)
			<-hold2
		}
	}
	oldPlanned := onPlanned.Swap(&ph)
	t.Cleanup(func() { onPlanned.Store(oldPlanned) })
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 4},
		"contentChanges": []any{map[string]any{"text": bad}}})
	select {
	case <-planned:
	case <-time.After(30 * time.Second):
		t.Fatalf("no diagnosis of a.go planned in 30 s\n%s", goroutines())
	}
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 5},
		"contentChanges": []any{map[string]any{"text": good}}})
	c.call("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
	c.mu.Lock()
	n := len(c.history[aFile])
	c.mu.Unlock()
	release2()
	c.waitDiags(aFile, func(d []map[string]any) bool { return len(d) == 0 })
	time.Sleep(2 * time.Second)
	staleSince(t, c, aFile, n, "after an edit that made a kept check old")
	var hv struct{ Contents struct{ Value string } }
	_ = json.Unmarshal(c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": lspPos{2, 5}}), &hv)
	if !strings.Contains(hv.Contents.Value, "F() int") {
		t.Errorf("hover of F after the edits: %q", hv.Contents.Value)
	}
}

// staleSince fails for each publication of file from the n-th on that has
// the error of the bad text, and when the last one has diagnostics.
func staleSince(t *testing.T, c *client, file string, n int, what string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if d := c.diags[file]; len(d) != 0 {
		t.Errorf("%s: diagnostics %v, want none", what, d)
	}
	for i, d := range c.history[file][n:] {
		for _, e := range d {
			if msg, _ := e["message"].(string); strings.Contains(msg, "cannot use") {
				t.Errorf("%s: publication %d has the error of the old text: %q", what, n+i, msg)
			}
		}
	}
}

// TestReopenDuringDiagnosis: the diagnosis that a close starts plans with
// no open file and waits; the file opens again with a new version. The
// diagnosis publishes nothing for the reopened file: not the old worker
// errors under the new version.
func TestReopenDuringDiagnosis(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package a\n\nfunc F() int {\n\treturn 1\n}\n"
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "a/a.go": src})
	aFile := filepath.Join(dir, "a", "a.go")
	var calls atomic.Int32
	worker := func(CheckRequest) (CheckResult, error) {
		if calls.Add(1) == 1 {
			// An analyzer's finding: the session shows it with the version
			// that the worker saw.
			return CheckResult{Diags: []diag{{File: aFile, Line: 4, Col: 9, Msg: "old worker error", Source: "vet"}}}, nil
		}
		return CheckResult{}, nil
	}
	c := startServerWith(t, Config{Env: env, Worker: worker, Indexer: noIndexer})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	open := func(v int) {
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": v, "text": src}})
	}
	open(1)
	c.waitDiags(aFile, func(d []map[string]any) bool { return len(d) > 0 })
	planned := make(chan struct{})
	hold := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)
	var armed atomic.Bool
	armed.Store(true)
	ph := func(p string) {
		if p == aFile && armed.CompareAndSwap(true, false) {
			close(planned)
			<-hold
		}
	}
	old := onPlanned.Swap(&ph)
	t.Cleanup(func() { onPlanned.Store(old) })
	c.notify("textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
	select {
	case <-planned:
	case <-time.After(30 * time.Second):
		t.Fatalf("no diagnosis after the close in 30 s\n%s", goroutines())
	}
	open(2)
	c.call("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
	c.mu.Lock()
	n := len(c.history[aFile])
	c.mu.Unlock()
	release()
	time.Sleep(3 * time.Second)
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, d := range c.history[aFile][n:] {
		for _, e := range d {
			if msg, _ := e["message"].(string); strings.Contains(msg, "old worker error") {
				t.Errorf("after the reopen: publication %d has the old worker error", n+i)
			}
		}
	}
}
