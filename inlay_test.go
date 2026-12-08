package goplz

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestInlayHints(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package b\n\nfunc add(x, y int) int { return x + y }\n\nfunc sum(base int, rest ...int) int { return base }\n\nfunc F() {\n\tn := add(1, 2)\n\tx := 3\n\t_ = add(x, n)\n\t_ = sum(1, 2, 3)\n\tfor i, s := range []string{\"a\"} {\n\t\t_, _ = i, s\n\t}\n\tm := map[string][]int{}\n\t_ = m\n\tk := \"é😀\"; _ = add(len(k), 2)\n}\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"b/b.go": src,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	bFile := filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": src}})
	hints := func(from, to int) string {
		var hs []inlayHint
		_ = json.Unmarshal(c.call("textDocument/inlayHint", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "range": lspRange{lspPos{from, 0}, lspPos{to, 0}}}), &hs)
		var l []string
		for _, h := range hs {
			if h.Kind == ihType && (!h.PaddingLeft || strings.HasPrefix(h.Label, " ")) {
				t.Errorf("type hint %q: want padding, not a space", h.Label)
			}
			l = append(l, fmt.Sprintf("%d:%d %s", h.Position.Line, h.Position.Character, h.Label))
		}
		return strings.Join(l, ", ")
	}
	want := "7:2 int, 7:10 x:, 7:13 y:, 8:2 int, 9:12 y:, 10:9 base:, 10:12 rest...:, 11:6 int, 11:9 string, 14:2 map[string][]int, 16:2 string, 16:21 x:, 16:29 y:"
	if got := hints(0, 20); got != want {
		t.Errorf("hints:\n got %s\nwant %s", got, want)
	}
	if got := hints(8, 8); got != "8:2 int" {
		t.Errorf("hints of line 8: %s", got)
	}
}
