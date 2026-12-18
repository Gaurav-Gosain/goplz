package goplz

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestSelectionRanges compares the selection ranges of seven positions with
// the reply of gopls 0.24 to the same request: each chain goes from the
// innermost node to the file. Ranges are 1-based line:character in UTF-16.
// A position past the end of the text fails the request, as in gopls.
func TestSelectionRanges(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "// Package p has a\n// two-line doc.\npackage p\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\n/* a block\n   comment é */\nconst (\n\tA = 1\n\tB = \x60x\ny\x60\n)\n\ntype T struct {\n\tX int\n\tY string\n}\n\nfunc F(a int,\n\tb string) (int, error) {\n\tswitch a {\n\tcase 1:\n\t\tfmt.Println(\"é😀\",\n\t\t\tb)\n\tdefault:\n\t}\n\tm := map[string]int{\"a\": 1,\n\t\t\"b\": 2}\n\t_ = m\n\tch := make(chan int)\n\tselect {\n\tcase <-ch:\n\t\treturn 0, nil\n\t}\n\t_ = strings.ToUpper(\"x\")\n\tif a > 0 { return 1, nil }\n\treturn 0, nil\n}\n\nfunc G() {}\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"p/p.go": src,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	f := filepath.Join(dir, "p", "p.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
	positions := []lspPos{{26, 8}, {26, 16}, {11, 2}, {0, 5}, {31, 4}, {43, 11}, {22, 0}, {26, 20}, {26, 18}}
	var rs []selRange
	if err := json.Unmarshal(c.call("textDocument/selectionRange", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}, "positions": positions}), &rs); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"27:7-27:14 27:3-27:14 27:3-28:6 27:3-28:6 26:2-28:6 25:11-30:3 25:2-30:3 24:25-42:2 23:1-42:2 3:1-44:12",
		"27:15-27:20 27:3-28:6 27:3-28:6 26:2-28:6 25:11-30:3 25:2-30:3 24:25-42:2 23:1-42:2 3:1-44:12",
		"12:1-16:2 3:1-44:12",
		"3:1-44:12",
		"32:3-32:6 32:3-32:9 31:7-32:10 31:2-32:10 24:25-42:2 23:1-42:2 3:1-44:12",
		"3:1-44:12",
		"23:1-42:2 3:1-44:12",
		"27:3-28:6 27:3-28:6 26:2-28:6 25:11-30:3 25:2-30:3 24:25-42:2 23:1-42:2 3:1-44:12",
		"27:15-27:20 27:3-28:6 27:3-28:6 26:2-28:6 25:11-30:3 25:2-30:3 24:25-42:2 23:1-42:2 3:1-44:12",
	}
	if len(rs) != len(want) {
		t.Fatalf("got %d chains, want %d", len(rs), len(want))
	}
	for i := range rs {
		var l []string
		for r := &rs[i]; r != nil; r = r.Parent {
			l = append(l, fmt.Sprintf("%d:%d-%d:%d", r.Range.Start.Line+1, r.Range.Start.Character+1, r.Range.End.Line+1, r.Range.End.Character+1))
		}
		if got := strings.Join(l, " "); got != want[i] {
			t.Errorf("position %d:%d:\n got %s\nwant %s", positions[i].Line, positions[i].Character, got, want[i])
		}
	}
	for _, p := range []lspPos{{26, 21}, {60, 0}} {
		if e := c.callErr("textDocument/selectionRange", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}, "positions": []lspPos{p}}); !strings.Contains(e, "outside the file") {
			t.Errorf("position %d:%d is outside the text: got error %q, want \"outside the file\"", p.Line, p.Character, e)
		}
	}
}
