package goplz

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A Go file outside any module ran a failing go list on every diagnose and
// told the editor nothing. It gets one diagnostic that says why, and its
// edits run no go list.
func TestFileOutsideModule(t *testing.T) {
	env := testEnv(t)
	const src = "package x\n\nfunc X() {}\n"
	dir := writeTree(t, map[string]string{"x/x.go": src})
	if inModule(env, dir) {
		t.Skip("the temporary directory is inside a module")
	}
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	f := filepath.Join(dir, "x", "x.go")
	before := goLists.Load()
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
	c.waitDiags(f, func(ds []map[string]any) bool {
		return len(ds) == 1 && strings.Contains(ds[0]["message"].(string), "outside a Go module")
	})
	for v := 2; v <= 4; v++ {
		c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "version": v}, "contentChanges": []map[string]any{{"text": src + "\n"}}})
		c.notify("textDocument/didSave", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}})
	}
	c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}, "position": lspPos{2, 5}})
	time.Sleep(300 * time.Millisecond)
	if n := goLists.Load() - before; n != 0 {
		t.Errorf("%d go list runs for a file outside a module, want 0", n)
	}
}
