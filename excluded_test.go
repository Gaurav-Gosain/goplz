package goplz

import (
	"path/filepath"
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

// A panic in a session's background work (here the worker) is logged and
// ends neither the daemon nor the session: requests still get answers.
func TestPanicInBackgroundWorkIsContained(t *testing.T) {
	env := testEnv(t)
	const src = "package a\n\nfunc A() {}\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": src,
	})
	c := startServerWith(t, Config{Env: env, Worker: func(CheckRequest) (CheckResult, error) { panic("worker bug") }})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile := filepath.Join(dir, "a", "a.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": src}})
	c.notify("textDocument/didSave", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
	time.Sleep(1500 * time.Millisecond) // the worker runs after the save
	c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": lspPos{2, 5}})
}
