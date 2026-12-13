package goplz

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A directory of single-file programs (every file package main with its own
// func main, each built alone with go run file.go) is one package to the go
// command, so every file got "main redeclared". Each such file is checked
// as its own program.
func TestDirOfSingleFilePrograms(t *testing.T) {
	env := testEnv(t)
	const a = "package main\n\nfunc helper() int { return 1 }\n\nfunc main() { _ = helper() }\n"
	const b = "package main\n\nfunc helper() string { return \"b\" }\n\nfunc main() { _ = helper() }\n"
	dir := writeTree(t, map[string]string{
		"go.mod":     "module example.com/m\n\ngo 1.22\n",
		"progs/a.go": a,
		"progs/b.go": b,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile := filepath.Join(dir, "progs", "a.go")
	bFile := filepath.Join(dir, "progs", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": a}})
	c.waitDiags(aFile, func(ds []map[string]any) bool { return len(ds) == 0 })
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": b}})
	c.waitDiags(bFile, func(ds []map[string]any) bool { return len(ds) == 0 })
	c.notify("textDocument/didSave", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
	time.Sleep(1500 * time.Millisecond) // the worker runs after the save
	for _, f := range []string{aFile, bFile} {
		c.mu.Lock()
		ds := c.diags[f]
		c.mu.Unlock()
		for _, d := range ds {
			if m, _ := d["message"].(string); strings.Contains(m, "redeclared") {
				t.Errorf("%s: %s", filepath.Base(f), m)
			}
		}
	}
	// Hover in b.go reads b.go's helper, not a.go's.
	var h struct{ Contents struct{ Value string } }
	_ = json.Unmarshal(c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": lspPos{4, 20}}), &h)
	if s := h.Contents.Value; !strings.Contains(s, "func helper() string") {
		t.Errorf("hover of helper in b.go: %q, want func helper() string", s)
	}
}
