package golsp

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// Two worktrees of one module whose package a differs: each session must
// see its own worktree's a, though the sessions share a daemon.
func TestWorktreesDiverge(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	bSrc := "package b\n\nimport \"example.com/m/a\"\n\nvar X = a.F\n"
	tree := func(sig string) string {
		return writeTree(t, map[string]string{
			"go.mod": "module example.com/m\n\ngo 1.22\n",
			"a/a.go": "package a\n\n// F is F.\nfunc F" + sig + " { panic(0) }\n",
			"b/b.go": bSrc,
		})
	}
	roots := []string{tree("(n int) int"), tree("(s string) bool")}
	want := []string{"func a.F(n int) int", "func a.F(s string) bool"}
	sh := NewShared()
	for i, root := range roots {
		c := startServerWith(t, Config{Env: env, Shared: sh})
		c.call("initialize", map[string]any{"rootUri": pathURI(root), "capabilities": map[string]any{}})
		bFile := filepath.Join(root, "b", "b.go")
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": bSrc}})
		var h struct{ Contents struct{ Value string } }
		_ = json.Unmarshal(c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, bSrc, "F", 0, 0)}), &h)
		if !strings.Contains(h.Contents.Value, want[i]) {
			t.Errorf("worktree %d: hover of a.F is %q, want %q", i, h.Contents.Value, want[i])
		}
	}
}
