package goplz

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestFoldingRanges compares the folding ranges of one file with the reply
// of gopls 0.24 to the same file, in character mode and in line mode
// (lineFoldingOnly, which VS Code and Neovim send). Positions are 1-based
// line:character in UTF-16, the form of "gopls folding_ranges".
func TestFoldingRanges(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "// Package p has a\n// two-line doc.\npackage p\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\n/* a block\n   comment é */\nconst (\n\tA = 1\n\tB = \x60x\ny\x60\n)\n\ntype T struct {\n\tX int\n\tY string\n}\n\nfunc F(a int,\n\tb string) (int, error) {\n\tswitch a {\n\tcase 1:\n\t\tfmt.Println(\"é😀\",\n\t\t\tb)\n\tdefault:\n\t}\n\tm := map[string]int{\"a\": 1,\n\t\t\"b\": 2}\n\t_ = m\n\tch := make(chan int)\n\tselect {\n\tcase <-ch:\n\t\treturn 0, nil\n\t}\n\t_ = strings.ToUpper(\"x\")\n\tif a > 0 { return 1, nil }\n\treturn 0, nil\n}\n\nfunc G() {}\n"
	dir := writeTree(t, map[string]string{
		"go.mod":   "module example.com/m\n\ngo 1.22\n",
		"p/p.go":   src,
		"p/bad.go": "package p\n\nfunc H() {\n\tx := (\n}\n",
	})
	folds := func(lineOnly bool, name string) string {
		c := startServer(t, env)
		caps := map[string]any{}
		if lineOnly {
			caps = map[string]any{"textDocument": map[string]any{"foldingRange": map[string]any{"lineFoldingOnly": true}}}
		}
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": caps})
		f := filepath.Join(dir, "p", name)
		var rs []foldRange
		if err := json.Unmarshal(c.call("textDocument/foldingRange", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}}), &rs); err != nil {
			t.Fatal(err)
		}
		var l []string
		for _, r := range rs {
			s := fmt.Sprintf("%d:%d-%d:%d", r.StartLine+1, r.StartCharacter+1, r.EndLine+1, r.EndCharacter+1)
			if r.Kind != "" {
				s += " " + r.Kind
			}
			l = append(l, s)
		}
		return strings.Join(l, ", ")
	}
	const wantChars = "1:19-2:17 comment, 5:9-8:1 imports, 10:11-11:16 comment, 12:8-16:1, 14:6-15:3, 18:16-21:1, 23:8-24:10, 24:13-24:23, 24:26-42:1, 25:12-30:2, 26:9-28:6, 27:15-28:5, 31:22-32:9, 34:13-34:21, 35:10-38:2, 36:12-37:16, 39:22-39:25, 40:12-40:27"
	if got := folds(false, "p.go"); got != wantChars {
		t.Errorf("character mode:\n got %s\nwant %s", got, wantChars)
	}
	const wantLines = "1:19-2:17 comment, 5:9-7:11 imports, 10:11-11:16 comment, 12:8-15:3, 14:6-15:3, 18:16-20:10, 24:26-41:15, 25:12-29:10, 26:9-28:6, 35:10-37:16, 36:12-37:16"
	if got := folds(true, "p.go"); got != wantLines {
		t.Errorf("line mode:\n got %s\nwant %s", got, wantLines)
	}
	if got := folds(false, "bad.go"); got != "" {
		t.Errorf("a file with a syntax error: got %s, want no ranges", got)
	}
}
