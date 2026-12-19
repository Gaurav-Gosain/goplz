package goplz

import (
	"path/filepath"
	"strings"
	"testing"
)

// A rename of a name that a package outside the workspace declares is
// refused, and the message says which names can be renamed.
func TestRenameOutsideWorkspace(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	src := "package a\n\nimport \"strings\"\n\nfunc A() string { return strings.ToUpper(\"a\") }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": src,
	})
	c := startServerWith(t, Config{Env: env})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	f := filepath.Join(dir, "a", "a.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
	r := map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}, "position": find(t, src, "ToUpper", 0, 0), "newName": "Up"}
	res := c.callErr("textDocument/rename", r)
	for _, want := range []string{"package strings is outside the workspace", "You can rename only the names that the workspace declares"} {
		if !strings.Contains(res, want) {
			t.Errorf("rename of strings.ToUpper: error %q, want it to contain %q", res, want)
		}
	}
}
