package goplz

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// TestRewrites asks for the refactor.rewrite actions at points of one file
// and compares them with the replies of gopls 0.24 (edits resolved):
// change quote, invert if, split and join lines, and eliminate dot import.
func TestRewrites(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package r\n\nimport (\n\t\"fmt\"\n\t. \"strings\"\n\t. \"go/token\"\n\ttk \"go/token\"\n)\n\nfunc F(a, b int, s string) (int, error) {\n\tif a == b {\n\t\tfmt.Println(\"eq\")\n\t} else {\n\t\treturn 0, nil\n\t}\n\tif !(a > 1) && b != 2 || s == \"\" {\n\t\ta++\n\t} else {\n\t\tb++\n\t}\n\tif ok() {\n\t\ta--\n\t} else if b > 3 {\n\t\tb--\n\t}\n\tx := \"tab\\there\"\n\ty := `raw \"q\" text`\n\tz := \"bad`tick\"\n\tfmt.Println(x, y, z, ToUpper(s), Repeat(\"a\", 2))\n\tfmt.Println(a,\n\t\tb, s)\n\treturn F(a, b,\n\t\ts)\n}\n\nfunc ok() bool { return true }\n\nfunc G(\n\ta int,\n\tb int,\n) {\n}\n\nvar m = map[string]int{\"a\": 1, \"b\": 2}\n\nfunc H(xs ...int) (n int, err error) {\n\tfor {\n\t\tif !(len(xs) >\n\t\t\t2) {\n\t\t\tn++\n\t\t} else {\n\t\t\tif n > 0 {\n\t\t\t\tbreak\n\t\t\t}\n\t\t\treturn 1, nil\n\t\t}\n\t}\n\tH(xs...)\n\tH(1, /* two */ 2,\n\t\t3)\n\tH(1, // one\n\t\t2)\n\tif x := n; x&2 == 0 {\n\t\tn = 1\n\t} else {\n\t\tn = 2\n\t}\n\tif xs[0] != 1 {\n\t} else {\n\t}\n\t_, _ = H(append(xs, 1)...)\n\treturn 0, nil\n}\n\nfunc shadow() {\n\tstrings := 1\n\t_ = ToLower(\"A\")\n\t_ = strings\n}\n\ntype T struct{ Reader int }\n\nvar _ = T{Reader: 1}\nvar _ = NewReader(\"x\")\n\nfunc V(a int, b ...int) {\n\tV(1,\n\t\tb...)\n\tV(1, /* x */ 2,\n\t\t3)\n}\n\nfunc K(a int, b int)int { return 0 }\n\nfunc dots() {\n\tif true {\n\t} else {\n\t}\n\tif a := 1; a > 0 {\n\t\ta++\n\t\ta--\n\t} else {\n\t\treturn\n\t}\n\t_ = Position{Filename: \"f\"}\n\t_ = tk.NoPos\n\t_ = NoPos\n}\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/rw\n\ngo 1.22\n",
		"r.go":   src,
	})
	f := filepath.Join(dir, "r.go")
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
	type flat struct {
		Title string  `json:"title"`
		Kind  string  `json:"kind"`
		Edits [][]any `json:"edits"`
	}
	actions := func(line, col int, only []string) string {
		p := lspPos{line, col}
		raw := c.call("textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": pathURI(f)},
			"range":        lspRange{p, p},
			"context":      map[string]any{"diagnostics": []any{}, "only": only},
		})
		var as []codeAction
		if err := json.Unmarshal(raw, &as); err != nil {
			t.Fatal(err)
		}
		out := []flat{}
		for _, a := range as {
			fl := flat{Title: a.Title, Kind: a.Kind}
			for _, e := range a.Edit.Changes[pathURI(f)] {
				fl.Edits = append(fl.Edits, []any{e.Range.Start.Line, e.Range.Start.Character, e.Range.End.Line, e.Range.End.Character, e.NewText})
			}
			out = append(out, fl)
		}
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(out); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(b.String(), "\n")
	}
	for _, w := range []struct {
		line, col int
		want      string
	}{
		{4, 2, "[{\"title\":\"Eliminate dot import\",\"kind\":\"refactor.rewrite.eliminateDotImport\",\"edits\":[[4,1,4,3,\"\"],[28,22,28,22,\"strings.\"],[28,34,28,34,\"strings.\"],[83,8,83,8,\"strings.\"]]}]"},
		{10, 5, "[{\"title\":\"Invert 'if' condition\",\"kind\":\"refactor.rewrite.invertIf\",\"edits\":[[10,4,10,10,\"a != b\"],[10,11,12,2,\"{\\n\\t\\treturn 0, nil\\n\\t}\"],[12,2,14,2,\"\\n\\n\\tfmt.Println(\\\"eq\\\")\"]]}]"},
		{15, 5, "[{\"title\":\"Invert 'if' condition\",\"kind\":\"refactor.rewrite.invertIf\",\"edits\":[[15,4,15,33,\"a > 1 || b == 2 && s != \\\"\\\"\"],[15,34,17,2,\"{\\n\\t\\tb++\\n\\t}\"],[17,8,19,2,\"{\\n\\t\\ta++\\n\\t}\"]]}]"},
		{20, 5, "[]"},
		{25, 8, "[{\"title\":\"Convert to raw string literal\",\"kind\":\"refactor.rewrite.changeQuote\",\"edits\":[[25,6,25,17,\"`tab\\there`\"]]}]"},
		{26, 8, "[{\"title\":\"Convert to interpreted string literal\",\"kind\":\"refactor.rewrite.changeQuote\",\"edits\":[[26,6,26,20,\"\\\"raw \\\\\\\"q\\\\\\\" text\\\"\"]]}]"},
		{27, 8, "[]"},
		{29, 14, "[{\"title\":\"Join arguments into one line\",\"kind\":\"refactor.rewrite.joinLines\",\"edits\":[[29,13,29,13,\"\"],[30,6,30,6,\"\"],[29,14,30,2,\", \"],[30,3,30,5,\", \"]]},{\"title\":\"Split arguments into separate lines\",\"kind\":\"refactor.rewrite.splitLines\",\"edits\":[[29,13,29,13,\"\\n\\t\\t\"],[30,6,30,6,\",\\n\\t\"],[29,14,30,2,\",\\n\\t\\t\"],[30,3,30,5,\",\\n\\t\\t\"]]}]"},
		{31, 11, "[{\"title\":\"Join arguments into one line\",\"kind\":\"refactor.rewrite.joinLines\",\"edits\":[[31,10,31,10,\"\"],[32,3,32,3,\"\"],[31,11,31,13,\", \"],[31,14,32,2,\", \"]]},{\"title\":\"Split arguments into separate lines\",\"kind\":\"refactor.rewrite.splitLines\",\"edits\":[[31,10,31,10,\"\\n\\t\\t\"],[32,3,32,3,\",\\n\\t\"],[31,11,31,13,\",\\n\\t\\t\"],[31,14,32,2,\",\\n\\t\\t\"]]}]"},
		{37, 5, "[]"},
		{43, 26, "[{\"title\":\"Split elements into separate lines\",\"kind\":\"refactor.rewrite.splitLines\",\"edits\":[[43,23,43,23,\"\\n\\t\"],[43,37,43,37,\",\\n\"],[43,29,43,31,\",\\n\\t\"]]}]"},
		{28, 30, "[]"},
		{45, 7, "[]"},
		{45, 20, "[{\"title\":\"Split results into separate lines\",\"kind\":\"refactor.rewrite.splitLines\",\"edits\":[[45,19,45,19,\"\\n\\t\"],[45,35,45,35,\",\\n\"],[45,24,45,26,\",\\n\\t\"]]}]"},
		{47, 6, "[{\"title\":\"Invert 'if' condition\",\"kind\":\"refactor.rewrite.invertIf\",\"edits\":[[47,5,48,5,\"(len(xs) >\\n\\t\\t\\t2)\"],[48,6,50,3,\"{\\n\\t\\t\\tif n > 0 {\\n\\t\\t\\t\\tbreak\\n\\t\\t\\t}\\n\\t\\t\\treturn 1, nil\\n\\t\\t}\"],[50,3,55,3,\"\\n\\n\\t\\tn++\"]]}]"},
		{51, 7, "[]"},
		{57, 3, "[]"},
		{58, 9, "[]"},
		{60, 3, "[]"},
		{62, 13, "[{\"title\":\"Invert 'if' condition\",\"kind\":\"refactor.rewrite.invertIf\",\"edits\":[[62,12,62,20,\"x&2 != 0\"],[62,21,64,2,\"{\\n\\t\\tn = 2\\n\\t}\"],[64,8,66,2,\"{\\n\\t\\tn = 1\\n\\t}\"]]}]"},
		{67, 5, "[{\"title\":\"Invert 'if' condition\",\"kind\":\"refactor.rewrite.invertIf\",\"edits\":[[67,4,67,14,\"xs[0] == 1\"],[67,15,68,2,\"{\\n\\t}\"],[68,8,69,2,\"{\\n\\t}\"]]}]"},
		{70, 10, "[]"},
		{70, 18, "[{\"title\":\"Split arguments into separate lines\",\"kind\":\"refactor.rewrite.splitLines\",\"edits\":[[70,17,70,17,\"\\n\\t\\t\"],[70,22,70,22,\",\\n\\t\"],[70,19,70,21,\",\\n\\t\\t\"]]}]"},
		{4, 2, "[{\"title\":\"Eliminate dot import\",\"kind\":\"refactor.rewrite.eliminateDotImport\",\"edits\":[[4,1,4,3,\"\"],[28,22,28,22,\"strings.\"],[28,34,28,34,\"strings.\"],[83,8,83,8,\"strings.\"]]}]"},
		{76, 6, "[]"},
		{82, 11, "[]"},
		{83, 9, "[]"},
		{86, 3, "[{\"title\":\"Join arguments into one line\",\"kind\":\"refactor.rewrite.joinLines\",\"edits\":[[86,3,86,3,\"\"],[87,3,87,6,\"\"],[86,4,87,2,\", \"],[87,3,87,3,\"...\"]]}]"},
		{88, 14, "[{\"title\":\"Join arguments into one line\",\"kind\":\"refactor.rewrite.joinLines\",\"edits\":[[88,3,88,3,\"\"],[89,3,89,3,\"\"],[88,4,88,6,\", \"],[88,15,89,2,\", \"]]},{\"title\":\"Split arguments into separate lines\",\"kind\":\"refactor.rewrite.splitLines\",\"edits\":[[88,3,88,3,\"\\n\\t\\t\"],[89,3,89,3,\",\\n\\t\"],[88,4,88,6,\",\\n\\t\\t\"],[88,15,89,2,\",\\n\\t\\t\"]]}]"},
		{92, 20, "[{\"title\":\"Split parameters into separate lines\",\"kind\":\"refactor.rewrite.splitLines\",\"edits\":[[92,7,92,7,\"\\n\\t\"],[92,19,92,19,\",\\n\"],[92,12,92,14,\",\\n\\t\"]]}]"},
		{95, 5, "[{\"title\":\"Invert 'if' condition\",\"kind\":\"refactor.rewrite.invertIf\",\"edits\":[[95,4,95,8,\"false\"],[95,9,96,2,\"{\\n\\t}\"],[96,8,97,2,\"{\\n\\t}\"]]}]"},
		{98, 2, "[{\"title\":\"Invert 'if' condition\",\"kind\":\"refactor.rewrite.invertIf\",\"edits\":[[98,12,98,17,\"a <= 0\"],[98,18,101,2,\"{\\n\\t\\treturn\\n\\t}\"],[101,2,103,2,\"\\n\\n\\ta++\\n\\ta--\"]]}]"},
		{5, 1, "[{\"title\":\"Eliminate dot import\",\"kind\":\"refactor.rewrite.eliminateDotImport\",\"edits\":[[5,1,5,3,\"\"],[104,5,104,5,\"token.\"],[106,5,106,5,\"token.\"]]}]"},
		{6, 1, "[]"},
	} {
		if got := actions(w.line, w.col, []string{"refactor.rewrite"}); got != w.want {
			t.Errorf("%d:%d:\n got %s\nwant %s", w.line, w.col, got, w.want)
		}
	}
	// The only filter selects one kind.
	if got := actions(29, 14, []string{"refactor.rewrite.splitLines"}); !strings.Contains(got, "Split arguments") || strings.Contains(got, "Join") {
		t.Errorf("only splitLines: got %s", got)
	}
	if got := actions(10, 5, []string{"quickfix"}); got != "[]" {
		t.Errorf("only quickfix: got %s, want no rewrites", got)
	}
}
