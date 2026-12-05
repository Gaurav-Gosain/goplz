package golsp

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// A method implements an interface method whatever its parameters and
// results are named.
func TestImplementationIgnoresNames(t *testing.T) {
	env := testEnv(t)
	src := "package a\n\ntype W interface{ Write(p []byte) (n int, err error) }\n\ntype B struct{}\n\nfunc (*B) Write(b []byte) (int, error) { return len(b), nil }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": src,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile := filepath.Join(dir, "a", "a.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": src}})
	var locs []location
	_ = json.Unmarshal(c.call("textDocument/implementation", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": find(t, src, "W", 0, 0)}), &locs)
	if len(locs) != 1 || locs[0].Range.Start != find(t, src, "B", 0, 0) {
		t.Errorf("implementations of W: %+v", locs)
	}
}
