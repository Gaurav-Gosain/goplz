package goplz

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A package whose files the build excludes has no files in its listing. A
// save of such a file once indexed an empty file list in runWorker, and the
// panic took down the daemon with every session in it.
func TestSaveOfExcludedFile(t *testing.T) {
	env := testEnv(t)
	const src = "//go:build ignore\n\npackage x\n\nfunc X() {}\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"x/x.go": src,
		"a/a.go": "package a\n\nfunc A() {}\n",
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	xFile := filepath.Join(dir, "x", "x.go")
	td := map[string]any{"uri": pathURI(xFile), "languageId": "go", "version": 1, "text": src}
	c.notify("textDocument/didOpen", map[string]any{"textDocument": td})
	c.notify("textDocument/didSave", map[string]any{"textDocument": map[string]any{"uri": pathURI(xFile)}})
	time.Sleep(1500 * time.Millisecond) // the worker runs after the save
	aFile := filepath.Join(dir, "a", "a.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": "package a\n\nfunc A() {}\n"}})
	c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": lspPos{2, 5}})
}

// A panic in a session's background work (here the worker) ends that
// session only: its state may be half updated. Another session goes on, and
// a new session gives correct diagnostics.
func TestPanicInBackgroundWorkIsContained(t *testing.T) {
	env := testEnv(t)
	const src = "package a\n\nvar X int = \"s\"\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": src,
	})
	aFile := filepath.Join(dir, "a", "a.go")
	open := func(c *client) {
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": src}})
	}
	typeError := func(ds []map[string]any) bool {
		for _, d := range ds {
			if m, _ := d["message"].(string); strings.Contains(m, "cannot use") {
				return true
			}
		}
		return false
	}
	sh := NewShared()
	bad := startServerWith(t, Config{Env: env, Shared: sh, Worker: func(CheckRequest) (CheckResult, error) { panic("worker bug") }})
	other := startServerWith(t, Config{Env: env, Shared: sh})
	open(bad)
	open(other)
	bad.notify("textDocument/didSave", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
	select {
	case <-bad.gone:
	case <-time.After(10 * time.Second):
		t.Fatal("the session with the panic did not end")
	}
	other.waitDiags(aFile, typeError)
	fresh := startServerWith(t, Config{Env: env, Shared: sh})
	open(fresh)
	fresh.waitDiags(aFile, typeError)
}
