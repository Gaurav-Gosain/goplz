package goplz

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

// An editor that opens the workspace through a symlinked directory (on
// macOS every temporary directory is one) gets answers in its own paths,
// although the go command reports the resolved ones.
func TestSymlinkedWorkspace(t *testing.T) {
	env := testEnv(t)
	aSrc := "package a\n\nfunc F() int { return 1 }\n"
	bSrc := "package b\n\nimport \"example.com/m/a\"\n\nvar X = a.F()\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aSrc,
		"b/b.go": bSrc,
	})
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skip(err)
	}
	uri := func(p string) string { return (&url.URL{Scheme: "file", Path: filepath.ToSlash(p)}).String() }
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": uri(link), "capabilities": map[string]any{}})
	bFile := filepath.Join(link, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri(bFile), "languageId": "go", "version": 1, "text": bSrc}})
	var locs []location
	_ = json.Unmarshal(c.call("textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": uri(bFile)}, "position": find(t, bSrc, "F", 0, 0)}), &locs)
	want := uri(filepath.Join(link, "a", "a.go"))
	if len(locs) != 1 || locs[0].URI != want {
		t.Fatalf("definition of a.F: got %+v, want %s", locs, want)
	}
}
