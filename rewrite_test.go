package goplz

import (
	"bytes"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// actionsAt is the code actions at line:col of f as one JSON line in the
// form of the gopls probe: title, kind and each edit as [line, col,
// end line, end col, text].
func actionsAt(t *testing.T, c *client, f string, line, col int, only []string) string {
	t.Helper()
	type flat struct {
		Title string  `json:"title"`
		Kind  string  `json:"kind"`
		Edits [][]any `json:"edits"`
	}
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

// TestRewrites asks for the refactor.rewrite actions at points of one file
// and compares them with the replies of gopls 0.24 (edits resolved), except
// where gopls writes wrong code (marked):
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
	actions := func(line, col int, only []string) string { return actionsAt(t, c, f, line, col, only) }
	for _, w := range []struct {
		line, col int
		want      string
	}{
		{4, 2, "[{\"title\":\"Eliminate dot import\",\"kind\":\"refactor.rewrite.eliminateDotImport\",\"edits\":[[4,1,4,3,\"\"],[28,22,28,22,\"strings.\"],[28,34,28,34,\"strings.\"],[83,8,83,8,\"strings.\"]]}]"},
		{10, 5, "[{\"title\":\"Invert 'if' condition\",\"kind\":\"refactor.rewrite.invertIf\",\"edits\":[[10,4,10,10,\"a != b\"],[10,11,12,2,\"{\\n\\t\\treturn 0, nil\\n\\t}\"],[12,2,14,2,\"\\n\\n\\tfmt.Println(\\\"eq\\\")\"]]}]"},
		// gopls 0.24 leaves out the parentheses, which changes the meaning.
		{15, 5, "[{\"title\":\"Invert 'if' condition\",\"kind\":\"refactor.rewrite.invertIf\",\"edits\":[[15,4,15,33,\"(a > 1 || b == 2) && s != \\\"\\\"\"],[15,34,17,2,\"{\\n\\t\\tb++\\n\\t}\"],[17,8,19,2,\"{\\n\\t\\ta++\\n\\t}\"]]}]"},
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
		// gopls 0.24 moves the body out of the if, where a is not defined.
		{98, 2, "[{\"title\":\"Invert 'if' condition\",\"kind\":\"refactor.rewrite.invertIf\",\"edits\":[[98,12,98,17,\"a <= 0\"],[98,18,101,2,\"{\\n\\t\\treturn\\n\\t}\"],[101,8,103,2,\"{\\n\\t\\ta++\\n\\t\\ta--\\n\\t}\"]]}]"},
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

// TestFillSwitch compares the fill switch actions with the replies of
// gopls 0.24: constants of a named type, implementations of an interface,
// nested switches, a tag that is not a dotted path, and each way to get
// fmt for the default case (add it to a group, add a declaration, a fresh
// name when fmt is shadowed, or the name of an existing import), and the
// unexported constants of another package left out.
func TestFillSwitch(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for i, tc := range []struct {
		src  string
		want map[[2]int]string
	}{
		{"package fs\n\nimport (\n\t\"time\"\n)\n\ntype Color int\n\nconst (\n\tRed Color = iota\n\tGreen\n\tBlue\n\tother = 9\n)\n\nconst hidden Color = 7\n\ntype Shape interface{ Area() float64 }\n\ntype Circle struct{}\n\nfunc (Circle) Area() float64 { return 0 }\n\ntype Square struct{}\n\nfunc (*Square) Area() float64 { return 0 }\n\ntype Alias = Circle\n\ntype holder struct{ c Color }\n\nfunc pick() Color { return Red }\n\nfunc F(c Color, s Shape, d time.Weekday, h holder, err error) {\n\tswitch c {\n\tcase Red:\n\t\tswitch d {\n\t\tcase time.Monday:\n\t\t}\n\t}\n\tswitch h.c {\n\t}\n\tswitch pick() {\n\t}\n\tswitch x := s.(type) {\n\tcase *Square:\n\t\t_ = x\n\t}\n\tswitch s.(type) {\n\tdefault:\n\t}\n\tswitch err.(type) {\n\t}\n\tswitch c {\n\tcase Green, Blue:\n\tdefault:\n\t}\n}\n", map[[2]int]string{
			{34, 2}: "[{\"title\":\"Add cases for Color\",\"kind\":\"refactor.rewrite.fillSwitch\",\"edits\":[[3,1,3,1,\"\\\"fmt\\\"\\n\\t\"],[39,1,39,1,\"case Blue:\\n\\tcase Green:\\n\\tcase hidden:\\n\\tdefault:\\n\\t\\tpanic(fmt.Sprintf(\\\"unexpected fs.Color: %#v\\\", c))\\n\\t\"]]}]",
			{37, 3}: "[{\"title\":\"Add cases for Color\",\"kind\":\"refactor.rewrite.fillSwitch\",\"edits\":[[3,1,3,1,\"\\\"fmt\\\"\\n\\t\"],[39,1,39,1,\"case Blue:\\n\\tcase Green:\\n\\tcase hidden:\\n\\tdefault:\\n\\t\\tpanic(fmt.Sprintf(\\\"unexpected fs.Color: %#v\\\", c))\\n\\t\"]]},{\"title\":\"Add cases for time.Weekday\",\"kind\":\"refactor.rewrite.fillSwitch\",\"edits\":[[3,1,3,1,\"\\\"fmt\\\"\\n\\t\"],[38,2,38,2,\"case time.Friday:\\n\\tcase time.Saturday:\\n\\tcase time.Sunday:\\n\\tcase time.Thursday:\\n\\tcase time.Tuesday:\\n\\tcase time.Wednesday:\\n\\tdefault:\\n\\t\\tpanic(fmt.Sprintf(\\\"unexpected time.Weekday: %#v\\\", d))\\n\\t\"]]}]",
			{40, 2}: "[{\"title\":\"Add cases for Color\",\"kind\":\"refactor.rewrite.fillSwitch\",\"edits\":[[3,1,3,1,\"\\\"fmt\\\"\\n\\t\"],[41,1,41,1,\"case Blue:\\n\\tcase Green:\\n\\tcase Red:\\n\\tcase hidden:\\n\\tdefault:\\n\\t\\tpanic(fmt.Sprintf(\\\"unexpected fs.Color: %#v\\\", h.c))\\n\\t\"]]}]",
			{42, 2}: "[{\"title\":\"Add cases for Color\",\"kind\":\"refactor.rewrite.fillSwitch\",\"edits\":[[43,1,43,1,\"case Blue:\\n\\tcase Green:\\n\\tcase Red:\\n\\tcase hidden:\\n\\tdefault:\\n\\t\\tpanic(\\\"unexpected fs.Color\\\")\\n\\t\"]]}]",
			{44, 2}: "[{\"title\":\"Add cases for Shape\",\"kind\":\"refactor.rewrite.fillSwitch\",\"edits\":[[3,1,3,1,\"\\\"fmt\\\"\\n\\t\"],[47,1,47,1,\"case Circle:\\n\\tdefault:\\n\\t\\tpanic(fmt.Sprintf(\\\"unexpected fs.Shape: %#v\\\", x))\\n\\t\"]]}]",
			{48, 2}: "[]",
			{51, 2}: "[]",
			{54, 2}: "[]",
		}},
		{"package fs\n\nimport \"time\"\n\ntype C int\n\nconst (\n\tX C = iota\n\tY\n)\n\nfunc F(c C, d time.Weekday) {\n\tfmt := 1\n\t_ = fmt\n\tswitch c {\n\t}\n}\n", map[[2]int]string{
			{14, 2}: "[{\"title\":\"Add cases for C\",\"kind\":\"refactor.rewrite.fillSwitch\",\"edits\":[[2,0,2,0,\"import fmt0 \\\"fmt\\\"\\n\\n\"],[15,1,15,1,\"case X:\\n\\tcase Y:\\n\\tdefault:\\n\\t\\tpanic(fmt0.Sprintf(\\\"unexpected fs.C: %#v\\\", c))\\n\\t\"]]}]",
		}},
		{"package fs\n\n// C is a kind.\ntype C int\n\nconst (\n\tX C = iota\n\tY\n)\n\nfunc F(c C) {\n\tswitch c {\n\t}\n}\n", map[[2]int]string{
			{11, 2}: "[{\"title\":\"Add cases for C\",\"kind\":\"refactor.rewrite.fillSwitch\",\"edits\":[[2,0,2,0,\"import \\\"fmt\\\"\\n\\n\"],[12,1,12,1,\"case X:\\n\\tcase Y:\\n\\tdefault:\\n\\t\\tpanic(fmt.Sprintf(\\\"unexpected fs.C: %#v\\\", c))\\n\\t\"]]}]",
		}},
		{"package fs\n\nimport f \"fmt\"\n\ntype C int\n\nconst (\n\tX C = iota\n\tY\n)\n\nfunc F(c C) {\n\tf.Println()\n\tswitch c {\n\t}\n}\n", map[[2]int]string{
			{13, 2}: "[{\"title\":\"Add cases for C\",\"kind\":\"refactor.rewrite.fillSwitch\",\"edits\":[[14,1,14,1,\"case X:\\n\\tcase Y:\\n\\tdefault:\\n\\t\\tpanic(f.Sprintf(\\\"unexpected fs.C: %#v\\\", c))\\n\\t\"]]}]",
		}},
		{"package fs\n\nimport \"text/template/parse\"\n\nfunc F(n parse.NodeType) {\n\tswitch n {\n\tcase parse.NodeText:\n\t}\n}\n", map[[2]int]string{
			{5, 2}: "[{\"title\":\"Add cases for parse.NodeType\",\"kind\":\"refactor.rewrite.fillSwitch\",\"edits\":[[2,0,2,0,\"import \\\"fmt\\\"\\n\\n\"],[7,1,7,1,\"case parse.NodeAction:\\n\\tcase parse.NodeBool:\\n\\tcase parse.NodeBreak:\\n\\tcase parse.NodeChain:\\n\\tcase parse.NodeCommand:\\n\\tcase parse.NodeComment:\\n\\tcase parse.NodeContinue:\\n\\tcase parse.NodeDot:\\n\\tcase parse.NodeField:\\n\\tcase parse.NodeIdentifier:\\n\\tcase parse.NodeIf:\\n\\tcase parse.NodeList:\\n\\tcase parse.NodeNil:\\n\\tcase parse.NodeNumber:\\n\\tcase parse.NodePipe:\\n\\tcase parse.NodeRange:\\n\\tcase parse.NodeString:\\n\\tcase parse.NodeTemplate:\\n\\tcase parse.NodeVariable:\\n\\tcase parse.NodeWith:\\n\\tdefault:\\n\\t\\tpanic(fmt.Sprintf(\\\"unexpected parse.NodeType: %#v\\\", n))\\n\\t\"]]}]",
		}},
	} {
		dir := writeTree(t, map[string]string{"go.mod": "module example.com/fs\n\ngo 1.22\n", "f.go": tc.src})
		f := filepath.Join(dir, "f.go")
		c := startServer(t, env)
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": tc.src}})
		for p, want := range tc.want {
			if got := actionsAt(t, c, f, p[0], p[1], []string{"refactor.rewrite"}); got != want {
				t.Errorf("file %d, %d:%d:\n got %s\nwant %s", i, p[0], p[1], got, want)
			}
		}
	}
}

// TestStructTags compares the add and remove struct tag actions with
// gopls 0.24 by the text after the edits (gopls sends a diff of the
// reformatted file, goplz one edit). The gopls edits are those that its
// gopls.modify_tags command applies, with no dialog.
func TestStructTags(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package tg\n\nimport \"time\"\n\ntype User struct {\n\tID        int\n\tFirstName string `xml:\"first\"`\n\tlastSeen  int\n\tHTTPAddr  string `json:\"addr,omitempty\"`\n\tEmbedded\n\tA, B int\n}\n\ntype Embedded struct{}\n\ntype Empty struct{}\n\ntype Nest struct {\n\tInner struct {\n\t\tDeepX int\n\t}\n\tV2Name, X_Y int\n\t*Embedded\n\ttime.Time\n\tURLs []string `yaml:\"u\" json:\"urls,omitempty\"`\n\tZ_W  int\n\tX中2  int\n}\n\nfunc local() {\n\ttype pt struct {\n\t\tXPos, YPos int\n\t}\n\t_ = pt{}\n}\n"
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/tg\n\ngo 1.22\n", "t.go": src})
	f := filepath.Join(dir, "t.go")
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
	apply := func(es []textEdit) string {
		slices.SortStableFunc(es, func(a, b textEdit) int {
			if a.Range.Start.Line != b.Range.Start.Line {
				return b.Range.Start.Line - a.Range.Start.Line
			}
			return b.Range.Start.Character - a.Range.Start.Character
		})
		s := []byte(src)
		for _, e := range es {
			at := func(p lspPos) int { return offsetOf(s, p.Line, byteCol(lineAt(s, p.Line), p.Character)) }
			a, b := at(e.Range.Start), at(e.Range.End)
			s = slices.Concat(s[:a], []byte(e.NewText), s[b:])
		}
		return string(s)
	}
	for _, w := range []struct {
		rng   lspRange
		gopls string
	}{
		{lspRange{lspPos{5, 2}, lspPos{5, 2}}, "[{\"title\":\"Add struct tags\",\"kind\":\"refactor.rewrite.addTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[5,14,5,14,\"    `json:\\\"id\\\"`\"],[6,30,6,30,\" json:\\\"first_name\\\"\"],[7,13,7,13,\"t    `json:\\\"las\"],[7,14,7,14,\"_seen\\\"`\"],[9,2,9,2,\"mbedded  `json:\\\"e\"],[9,9,9,9,\"\\\"`\"],[10,5,10,5,\"     \"],[10,9,10,9,\" `json:\\\"a\\\"`\"]]}]"},
		{lspRange{lspPos{6, 2}, lspPos{6, 2}}, "[{\"title\":\"Add struct tags\",\"kind\":\"refactor.rewrite.addTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[5,14,5,14,\"    `json:\\\"id\\\"`\"],[6,30,6,30,\" json:\\\"first_name\\\"\"],[7,13,7,13,\"t    `json:\\\"las\"],[7,14,7,14,\"_seen\\\"`\"],[9,2,9,2,\"mbedded  `json:\\\"e\"],[9,9,9,9,\"\\\"`\"],[10,5,10,5,\"     \"],[10,9,10,9,\" `json:\\\"a\\\"`\"]]},{\"title\":\"Remove struct tags\",\"kind\":\"refactor.rewrite.removeTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[6,17,6,31,\"\"],[8,17,8,41,\"\"]]}]"},
		{lspRange{lspPos{4, 6}, lspPos{4, 6}}, "[]"},
		{lspRange{lspPos{15, 6}, lspPos{15, 6}}, "[]"},
		{lspRange{lspPos{5, 0}, lspPos{7, 0}}, "[{\"title\":\"Add struct tags\",\"kind\":\"refactor.rewrite.addTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[5,14,5,14,\"    `json:\\\"id\\\"`\"],[6,22,6,22,\":\\\"first\\\" json\"],[6,29,6,29,\"_name\"]]},{\"title\":\"Remove struct tags\",\"kind\":\"refactor.rewrite.removeTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[6,17,6,31,\"\"]]}]"},
		{lspRange{lspPos{15, 11}, lspPos{15, 11}}, "[{\"title\":\"Add struct tags\",\"kind\":\"refactor.rewrite.addTags\",\"command\":\"gopls.modify_tags\",\"edits\":[]},{\"title\":\"Remove struct tags\",\"kind\":\"refactor.rewrite.removeTags\",\"command\":\"gopls.modify_tags\",\"edits\":[]}]"},
		{lspRange{lspPos{19, 3}, lspPos{19, 3}}, "[{\"title\":\"Add struct tags\",\"kind\":\"refactor.rewrite.addTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[19,11,19,11,\" `json:\\\"deep_x\\\"`\"],[20,2,20,2,\" `json:\\\"inner\\\"`\"]]}]"},
		{lspRange{lspPos{18, 2}, lspPos{18, 2}}, "[{\"title\":\"Add struct tags\",\"kind\":\"refactor.rewrite.addTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[19,11,19,11,\" `json:\\\"deep_x\\\"`\"],[20,2,20,2,\" `json:\\\"inner\\\"`\"],[21,16,21,16,\" `json:\\\"v_2_name\\\"`\"],[25,9,25,9,\"      `json:\\\"z_w\\\"`\"],[26,9,26,9,\"      `json:\\\"x_中_2\\\"`\"]]}]"},
		{lspRange{lspPos{21, 2}, lspPos{24, 3}}, "[{\"title\":\"Add struct tags\",\"kind\":\"refactor.rewrite.addTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[21,16,21,16,\" `json:\\\"v_2_name\\\"`\"]]},{\"title\":\"Remove struct tags\",\"kind\":\"refactor.rewrite.removeTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[24,14,24,47,\"\"]]}]"},
		{lspRange{lspPos{31, 3}, lspPos{31, 3}}, "[{\"title\":\"Add struct tags\",\"kind\":\"refactor.rewrite.addTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[31,16,31,16,\" `json:\\\"x_pos\\\"`\"]]}]"},
		{lspRange{lspPos{24, 2}, lspPos{24, 2}}, "[{\"title\":\"Add struct tags\",\"kind\":\"refactor.rewrite.addTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[19,11,19,11,\" `json:\\\"deep_x\\\"`\"],[20,2,20,2,\" `json:\\\"inner\\\"`\"],[21,16,21,16,\" `json:\\\"v_2_name\\\"`\"],[25,9,25,9,\"      `json:\\\"z_w\\\"`\"],[26,9,26,9,\"      `json:\\\"x_中_2\\\"`\"]]},{\"title\":\"Remove struct tags\",\"kind\":\"refactor.rewrite.removeTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[24,14,24,47,\"\"]]}]"},
		{lspRange{lspPos{29, 0}, lspPos{33, 0}}, "[{\"title\":\"Add struct tags\",\"kind\":\"refactor.rewrite.addTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[31,16,31,16,\" `json:\\\"x_pos\\\"`\"]]}]"},
		{lspRange{lspPos{25, 1}, lspPos{25, 1}}, "[{\"title\":\"Add struct tags\",\"kind\":\"refactor.rewrite.addTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[19,11,19,11,\" `json:\\\"deep_x\\\"`\"],[20,2,20,2,\" `json:\\\"inner\\\"`\"],[21,16,21,16,\" `json:\\\"v_2_name\\\"`\"],[25,9,25,9,\"      `json:\\\"z_w\\\"`\"],[26,9,26,9,\"      `json:\\\"x_中_2\\\"`\"]]}]"},
		{lspRange{lspPos{26, 1}, lspPos{26, 1}}, "[{\"title\":\"Add struct tags\",\"kind\":\"refactor.rewrite.addTags\",\"command\":\"gopls.modify_tags\",\"edits\":[[19,11,19,11,\" `json:\\\"deep_x\\\"`\"],[20,2,20,2,\" `json:\\\"inner\\\"`\"],[21,16,21,16,\" `json:\\\"v_2_name\\\"`\"],[25,9,25,9,\"      `json:\\\"z_w\\\"`\"],[26,9,26,9,\"      `json:\\\"x_中_2\\\"`\"]]}]"},
	} {
		var want []struct {
			Title string
			Edits [][]any
		}
		if err := json.Unmarshal([]byte(w.gopls), &want); err != nil {
			t.Fatal(err)
		}
		var got []codeAction
		raw := c.call("textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": pathURI(f)},
			"range":        w.rng,
			"context":      map[string]any{"diagnostics": []any{}, "only": []string{"refactor.rewrite.addTags", "refactor.rewrite.removeTags"}},
		})
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("null")) {
			t.Errorf("%v: null in %s", w.rng, raw)
		}
		if len(got) != len(want) {
			t.Errorf("%v: got %d actions, want %d (%s)", w.rng, len(got), len(want), raw)
			continue
		}
		for i := range want {
			var es []textEdit
			for _, e := range want[i].Edits {
				n := func(k int) int { return int(e[k].(float64)) }
				es = append(es, textEdit{Range: lspRange{lspPos{n(0), n(1)}, lspPos{n(2), n(3)}}, NewText: e[4].(string)})
			}
			if got[i].Title != want[i].Title {
				t.Errorf("%v: action %d is %q, want %q", w.rng, i, got[i].Title, want[i].Title)
			}
			if g, w2 := apply(got[i].Edit.Changes[pathURI(f)]), apply(es); g != w2 {
				t.Errorf("%v: %s gives\n%s\nwant\n%s", w.rng, want[i].Title, g, w2)
			}
		}
	}
}

// TestParamRewrites compares remove unused parameter and move parameter
// left and right with gopls 0.24 by the text of each file after the edits,
// over two packages. Then it checks where goplz refuses what gopls's
// inliner can do (an argument with effects, a function value, a method, a
// generic function), a package with errors, and that the actions need an
// explicit request.
func TestParamRewrites(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	files := map[string]string{
		"go.mod": "module example.com/cs\n\ngo 1.22\n",
		"p/p.go": "package p\n\nfunc Rm(a int, b string, c int) int { return a + c }\n\nfunc Grp(a, b int, c string) int { return a + len(c) }\n\nfunc Mv(a int, b string) int { return a + len(b) }\n\nfunc Mv2(a, b int) int { return a - b }\n\nfunc V(a int, xs ...int) int { return a }\n\nfunc g() string { return \"\" }\n\nfunc use() {\n\tx := 1\n\t_ = Rm(x, \"s\", 2)\n\t_ = Grp(1, 2, \"c\")\n\t_ = Mv(1, \"m\")\n\t_ = Mv2(x, 2)\n\t_ = V(1, 2, 3)\n\t_ = V(1, []int{4}...)\n}\n\nfunc U(int, string) {}\n\nfunc W(_ string, n int) int { return n }\n\nfunc Rec(n int, unused string) int {\n\tif n == 0 {\n\t\treturn 0\n\t}\n\treturn Rec(n-1, \"r\")\n}\n\nfunc callU() {\n\tU(1, \"a\")\n\t_ = W(\"w\", 2)\n\t_ = Rec(3, \"x\")\n}\n",
		"q/q.go": "package q\n\nimport \"example.com/cs/p\"\n\nfunc Q() int {\n\treturn p.Rm(3, \"q\", 4) + p.Mv(5, \"n\")\n}\n",
		"r/r.go": "package r\n\nfunc Rm(a int, b string, c int) int { return a + c }\n\nfunc Mv(a int, b string) int { return a + len(b) }\n\ntype T struct{}\n\nfunc (T) M(a int, b string) {}\n\nfunc G[X any](a X, b string) X { return a }\n\nfunc g() string { return \"\" }\n\nfunc use() {\n\t_ = Rm(1, g(), 2)\n\tf := Mv\n\t_ = f\n\tT{}.M(1, \"m\")\n\t_ = G(1, \"g\")\n}\n",
		"e/e.go": "package e\n\nfunc E(a int, b string) int { return a }\n\nfunc use() {\n\t_ = E(1, \"x\")\n\tvar unused int\n}\n",
	}
	dir := writeTree(t, files)
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	open := func(name string) string {
		f := filepath.Join(dir, name)
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": files[name]}})
		return f
	}
	pf := open("p/p.go")
	rf := open("r/r.go")
	ef := open("e/e.go")
	all := []string{"refactor.rewrite.removeUnusedParam", "refactor.rewrite.moveParamLeft", "refactor.rewrite.moveParamRight"}
	ask := func(f string, p lspPos, only []string, trigger int) []codeAction {
		ctx := map[string]any{"diagnostics": []any{}, "triggerKind": trigger}
		if only != nil {
			ctx["only"] = only
		}
		raw := c.call("textDocument/codeAction", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}, "range": lspRange{p, p}, "context": ctx})
		var as []codeAction
		if err := json.Unmarshal(raw, &as); err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(as, func(a codeAction) bool { return !slices.Contains(all, a.Kind) })
	}
	// apply returns each file of the tree after the edits.
	apply := func(by map[string][]textEdit) map[string]string {
		out := map[string]string{}
		for name, src := range files {
			es := by[name]
			slices.SortStableFunc(es, func(a, b textEdit) int {
				if a.Range.Start.Line != b.Range.Start.Line {
					return b.Range.Start.Line - a.Range.Start.Line
				}
				return b.Range.Start.Character - a.Range.Start.Character
			})
			s := []byte(src)
			for _, e := range es {
				at := func(p lspPos) int { return offsetOf(s, p.Line, byteCol(lineAt(s, p.Line), p.Character)) }
				a, b := at(e.Range.Start), at(e.Range.End)
				s = slices.Concat(s[:a], []byte(e.NewText), s[b:])
			}
			out[name] = string(s)
		}
		return out
	}
	rel := func(uri string) string {
		r, _ := filepath.Rel(dir, uriPath(uri))
		return filepath.ToSlash(r)
	}
	for _, w := range []struct {
		pos   lspPos
		gopls string
	}{
		{lspPos{2, 15}, "[{\"title\":\"Remove unused parameter\",\"kind\":\"refactor.rewrite.removeUnusedParam\",\"edits\":[[\"p/p.go\",2,9,2,23,\"\"],[\"p/p.go\",16,9,16,14,\"\"],[\"q/q.go\",5,14,5,19,\"\"]]},{\"title\":\"Move parameter left\",\"kind\":\"refactor.rewrite.moveParamLeft\",\"edits\":[[\"p/p.go\",2,8,2,15,\"\"],[\"p/p.go\",2,23,2,23,\", a\"],[\"p/p.go\",16,8,16,11,\"\"],[\"p/p.go\",16,14,16,14,\", x\"],[\"q/q.go\",5,13,5,16,\"\"],[\"q/q.go\",5,19,5,19,\", 3\"]]},{\"title\":\"Move parameter right\",\"kind\":\"refactor.rewrite.moveParamRight\",\"edits\":[[\"p/p.go\",2,9,2,9,\",\"],[\"p/p.go\",2,10,2,10,\"c \"],[\"p/p.go\",2,23,2,30,\"\"],[\"p/p.go\",16,9,16,9,\", 2\"],[\"p/p.go\",16,14,16,17,\"\"],[\"q/q.go\",5,16,5,16,\"4, \"],[\"q/q.go\",5,19,5,22,\"\"]]}]"},
		{lspPos{4, 12}, "[{\"title\":\"Remove unused parameter\",\"kind\":\"refactor.rewrite.removeUnusedParam\",\"edits\":[[\"p/p.go\",4,10,4,13,\"\"],[\"p/p.go\",17,10,17,13,\"\"]]},{\"title\":\"Move parameter left\",\"kind\":\"refactor.rewrite.moveParamLeft\",\"edits\":[[\"p/p.go\",4,9,4,10,\"b\"],[\"p/p.go\",4,12,4,13,\"a\"],[\"p/p.go\",17,9,17,10,\"2\"],[\"p/p.go\",17,12,17,13,\"1\"]]},{\"title\":\"Move parameter right\",\"kind\":\"refactor.rewrite.moveParamRight\",\"edits\":[[\"p/p.go\",4,10,4,11,\"\"],[\"p/p.go\",4,12,4,14,\"\"],[\"p/p.go\",4,27,4,27,\", b int\"],[\"p/p.go\",17,10,17,13,\"\"],[\"p/p.go\",17,18,17,18,\", 2\"]]}]"},
		{lspPos{6, 8}, "[{\"title\":\"Move parameter right\",\"kind\":\"refactor.rewrite.moveParamRight\",\"edits\":[[\"p/p.go\",6,8,6,9,\"b\"],[\"p/p.go\",6,10,6,10,\"str\"],[\"p/p.go\",6,12,6,13,\"g\"],[\"p/p.go\",6,15,6,16,\"a\"],[\"p/p.go\",6,17,6,20,\"\"],[\"p/p.go\",6,22,6,23,\"t\"],[\"p/p.go\",18,8,18,11,\"\"],[\"p/p.go\",18,14,18,14,\", 1\"],[\"q/q.go\",5,31,5,34,\"\"],[\"q/q.go\",5,37,5,37,\", 5\"]]}]"},
		{lspPos{6, 15}, "[{\"title\":\"Move parameter left\",\"kind\":\"refactor.rewrite.moveParamLeft\",\"edits\":[[\"p/p.go\",6,8,6,9,\"b\"],[\"p/p.go\",6,10,6,10,\"str\"],[\"p/p.go\",6,12,6,13,\"g\"],[\"p/p.go\",6,15,6,16,\"a\"],[\"p/p.go\",6,17,6,20,\"\"],[\"p/p.go\",6,22,6,23,\"t\"],[\"p/p.go\",18,8,18,11,\"\"],[\"p/p.go\",18,14,18,14,\", 1\"],[\"q/q.go\",5,31,5,34,\"\"],[\"q/q.go\",5,37,5,37,\", 5\"]]}]"},
		{lspPos{8, 9}, "[{\"title\":\"Move parameter right\",\"kind\":\"refactor.rewrite.moveParamRight\",\"edits\":[[\"p/p.go\",8,9,8,10,\"b\"],[\"p/p.go\",8,12,8,13,\"a\"],[\"p/p.go\",19,9,19,10,\"2\"],[\"p/p.go\",19,12,19,13,\"x\"]]}]"},
		{lspPos{8, 12}, "[{\"title\":\"Move parameter left\",\"kind\":\"refactor.rewrite.moveParamLeft\",\"edits\":[[\"p/p.go\",8,9,8,10,\"b\"],[\"p/p.go\",8,12,8,13,\"a\"],[\"p/p.go\",19,9,19,10,\"2\"],[\"p/p.go\",19,12,19,13,\"x\"]]}]"},
		{lspPos{10, 14}, "[{\"title\":\"Remove unused parameter\",\"kind\":\"refactor.rewrite.removeUnusedParam\",\"edits\":[[\"p/p.go\",10,12,10,23,\"\"],[\"p/p.go\",20,8,20,14,\"\"],[\"p/p.go\",21,8,21,21,\"\"]]}]"},
		{lspPos{10, 7}, "[]"},
		{lspPos{24, 7}, "[{\"title\":\"Remove unused parameter\",\"kind\":\"refactor.rewrite.removeUnusedParam\",\"edits\":[[\"p/p.go\",24,7,24,12,\"\"],[\"p/p.go\",36,3,36,6,\"\"]]},{\"title\":\"Move parameter right\",\"kind\":\"refactor.rewrite.moveParamRight\",\"edits\":[[\"p/p.go\",24,7,24,12,\"\"],[\"p/p.go\",24,18,24,18,\", int\"],[\"p/p.go\",36,3,36,6,\"\"],[\"p/p.go\",36,9,36,9,\", 1\"]]}]"},
		{lspPos{24, 12}, "[{\"title\":\"Remove unused parameter\",\"kind\":\"refactor.rewrite.removeUnusedParam\",\"edits\":[[\"p/p.go\",24,10,24,18,\"\"],[\"p/p.go\",36,4,36,9,\"\"]]},{\"title\":\"Move parameter left\",\"kind\":\"refactor.rewrite.moveParamLeft\",\"edits\":[[\"p/p.go\",24,7,24,12,\"\"],[\"p/p.go\",24,18,24,18,\", int\"],[\"p/p.go\",36,3,36,6,\"\"],[\"p/p.go\",36,9,36,9,\", 1\"]]}]"},
		{lspPos{26, 7}, "[{\"title\":\"Remove unused parameter\",\"kind\":\"refactor.rewrite.removeUnusedParam\",\"edits\":[[\"p/p.go\",26,7,26,17,\"\"],[\"p/p.go\",37,7,37,12,\"\"]]},{\"title\":\"Move parameter right\",\"kind\":\"refactor.rewrite.moveParamRight\",\"edits\":[[\"p/p.go\",26,7,26,7,\"n int, \"],[\"p/p.go\",26,15,26,22,\"\"],[\"p/p.go\",37,7,37,7,\"2, \"],[\"p/p.go\",37,10,37,13,\"\"]]}]"},
		{lspPos{28, 17}, "[{\"title\":\"Remove unused parameter\",\"kind\":\"refactor.rewrite.removeUnusedParam\",\"edits\":[[\"p/p.go\",28,14,28,29,\"\"],[\"p/p.go\",32,13,32,13,\" \"],[\"p/p.go\",32,14,32,14,\" \"],[\"p/p.go\",32,15,32,20,\"\"],[\"p/p.go\",38,10,38,15,\"\"]]},{\"title\":\"Move parameter left\",\"kind\":\"refactor.rewrite.moveParamLeft\",\"edits\":[[\"p/p.go\",28,9,28,16,\"\"],[\"p/p.go\",28,29,28,29,\", n int\"],[\"p/p.go\",32,12,32,12,\"\\\"r\\\", \"],[\"p/p.go\",32,15,32,20,\"\"],[\"p/p.go\",38,9,38,12,\"\"],[\"p/p.go\",38,15,38,15,\", 3\"]]}]"},
	} {
		var want []struct {
			Title string
			Edits [][]any
		}
		if err := json.Unmarshal([]byte(w.gopls), &want); err != nil {
			t.Fatal(err)
		}
		got := ask(pf, w.pos, all, 1)
		if len(got) != len(want) {
			t.Errorf("%v: got %d actions, want %d", w.pos, len(got), len(want))
			continue
		}
		for i := range want {
			wb := map[string][]textEdit{}
			for _, e := range want[i].Edits {
				n := func(k int) int { return int(e[k].(float64)) }
				wb[e[0].(string)] = append(wb[e[0].(string)], textEdit{Range: lspRange{lspPos{n(1), n(2)}, lspPos{n(3), n(4)}}, NewText: e[5].(string)})
			}
			gb := map[string][]textEdit{}
			for uri, es := range got[i].Edit.Changes {
				gb[rel(uri)] = append(gb[rel(uri)], es...)
			}
			if got[i].Title != want[i].Title {
				t.Errorf("%v: action %d is %q, want %q", w.pos, i, got[i].Title, want[i].Title)
			}
			if g, w2 := apply(gb), apply(wb); !maps.Equal(g, w2) {
				t.Errorf("%v: %s gives\n%v\nwant\n%v", w.pos, want[i].Title, g, w2)
			}
		}
	}
	titles := func(as []codeAction) string {
		var ts []string
		for _, a := range as {
			ts = append(ts, a.Title)
		}
		return strings.Join(ts, ", ")
	}
	for _, w := range []struct {
		name string
		f    string
		pos  lspPos
		want string
	}{
		{"b of Rm: an argument with effects", rf, lspPos{2, 15}, ""},
		{"a of Mv: a function value", rf, lspPos{4, 8}, ""},
		{"a method", rf, lspPos{8, 11}, ""},
		{"a generic function", rf, lspPos{10, 19}, ""},
		{"a package with errors", ef, lspPos{2, 14}, ""},
	} {
		if got := titles(ask(w.f, w.pos, all, 1)); got != w.want {
			t.Errorf("%s: got %q, want %q", w.name, got, w.want)
		}
	}
	// Only an explicit request computes them.
	at := lspPos{2, 15}
	if got := titles(ask(pf, at, nil, 2)); got != "" {
		t.Errorf("automatic request: got %q, want none", got)
	}
	if got := titles(ask(pf, at, nil, 1)); got != "Remove unused parameter, Move parameter left, Move parameter right" {
		t.Errorf("invoked request: got %q", got)
	}
	if got := titles(ask(pf, at, []string{"refactor.rewrite.moveParamLeft"}, 2)); got != "Move parameter left" {
		t.Errorf("only moveParamLeft: got %q", got)
	}
}

// TestRewriteReviewCatchers holds the catchers of review findings on the
// rewrites: a panic on a file whose gofmt output only adds to it, nested
// calls to a function whose parameter goes, a generic type in a type
// switch, struct tags on a plain cursor move, and a struct tag edit that
// reformats code outside the struct.
func TestRewriteReviewCatchers(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	files := map[string]string{
		"go.mod": "module example.com/rc\n\ngo 1.22\n",
		"a/a.go": "package a\n\ntype T struct{}",
		"n/n.go": "package n\n\nfunc f(_ int, b int) int { return b }\n\nfunc use() int {\n\treturn f(1, f(2, 3))\n}\n",
		"s/s.go": "package s\n\ntype Shape interface{ Area() float64 }\n\ntype Gen[T any] struct{}\n\nfunc (Gen[T]) Area() float64 { return 0 }\n\ntype Sq struct{}\n\nfunc (Sq) Area() float64 { return 0 }\n\nfunc F(s Shape) {\n\tswitch s.(type) {\n\t}\n}\n",
		"t/t.go": "package t\n\nfunc  messy( ) {\n}\n\ntype U struct {\n\tName string\n}\n",
		"v/v.go": "package v\n\ntype V struct {\n\tName string `json:\"name\"`\n\n\tOther   int\n}\n",
		"w/w.go": "package w\n\nvar  x = 1\ntype W struct{ A int }\n",
		"x/x.go": "package x\n\ntype X struct {\n\tA int\n  // c\n\tB int\n\n\tC int\n}\n",
		"y/y.go": "package y\n\ntype Y struct {\n\tA int `json:\"a\"`\n\tB map[string]int\n}\n",
	}
	dir := writeTree(t, files)
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	ask := func(name string, p lspPos, only []string, trigger int) []codeAction {
		f := filepath.Join(dir, name)
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": files[name]}})
		ctx := map[string]any{"diagnostics": []any{}, "triggerKind": trigger}
		if only != nil {
			ctx["only"] = only
		}
		raw := c.call("textDocument/codeAction", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}, "range": lspRange{p, p}, "context": ctx})
		var as []codeAction
		if err := json.Unmarshal(raw, &as); err != nil {
			t.Fatalf("%s: %v (%s)", name, err, raw)
		}
		return as
	}
	kinds := func(as []codeAction) []string {
		var ks []string
		for _, a := range as {
			ks = append(ks, a.Kind)
		}
		return ks
	}
	// 1. The old text is a prefix of the gofmt output (no final newline).
	if as := ask("a/a.go", lspPos{2, 8}, nil, 1); !slices.Contains(kinds(as), "refactor.rewrite.addTags") {
		t.Errorf("a.go: got %v, want the add tags action", kinds(as))
	}
	// 2. f(1, f(2, 3)): the edits of the two calls would overlap.
	if as := ask("n/n.go", lspPos{2, 7}, []string{"refactor.rewrite.removeUnusedParam"}, 1); len(as) != 0 {
		t.Errorf("nested calls: got %v, want no action", kinds(as))
	}
	// 7. A generic type is no case of a type switch.
	as := ask("s/s.go", lspPos{13, 2}, []string{"refactor.rewrite.fillSwitch"}, 1)
	if len(as) != 1 || len(as[0].Edit.Changes) != 1 {
		t.Fatalf("fill switch: got %v", as)
	}
	for _, es := range as[0].Edit.Changes {
		for _, e := range es {
			if strings.Contains(e.NewText, "Gen") || !strings.Contains(e.NewText, "case Sq:") && strings.Contains(e.NewText, "case") {
				t.Errorf("fill switch: edit %q", e.NewText)
			}
		}
	}
	// 10. No struct tag actions on a plain cursor move; the edit keeps to
	// the struct.
	if as := ask("t/t.go", lspPos{6, 2}, nil, 2); slices.Contains(kinds(as), "refactor.rewrite.addTags") {
		t.Errorf("automatic request: got %v, want no struct tag actions", kinds(as))
	}
	as = ask("t/t.go", lspPos{6, 2}, []string{"refactor.rewrite.addTags"}, 2)
	if len(as) != 1 {
		t.Fatalf("add tags: got %v", kinds(as))
	}
	for _, es := range as[0].Edit.Changes {
		for _, e := range es {
			if e.Range.Start.Line < 5 {
				t.Errorf("add tags edits line %d, outside the struct: %q", e.Range.Start.Line, e.NewText)
			}
		}
	}
	// Only the changed fields are formatted: Other has no tag to remove,
	// so its line keeps its spaces.
	as = ask("v/v.go", lspPos{3, 2}, []string{"refactor.rewrite.removeTags"}, 1)
	if len(as) != 1 {
		t.Fatalf("remove tags: got %v", kinds(as))
	}
	for _, es := range as[0].Edit.Changes {
		for _, e := range es {
			if e.Range.End.Line > 4 {
				t.Errorf("remove tags edits lines %d-%d, past the changed field: %q", e.Range.Start.Line, e.Range.End.Line, e.NewText)
			}
		}
	}
	// gofmt merges the tag change with the unformatted line before the
	// struct into one hunk: the edit cannot keep to the struct, so there
	// is no action.
	if as := ask("w/w.go", lspPos{3, 17}, []string{"refactor.rewrite.addTags"}, 1); len(as) != 0 {
		t.Errorf("w.go: got %d actions (%v), want none", len(as), as)
	}
	// The same when another field's edit could be kept: the action would
	// add some tags only.
	if as := ask("x/x.go", lspPos{3, 2}, []string{"refactor.rewrite.addTags"}, 1); len(as) != 0 {
		t.Errorf("x.go: got %d actions (%v), want none", len(as), as)
	}
	// A field before the changed one in the same block moves its tag to
	// the new column: its line is part of the edit.
	yf := filepath.Join(dir, "y/y.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(yf), "languageId": "go", "version": 1, "text": files["y/y.go"]}})
	raw := c.call("textDocument/codeAction", map[string]any{"textDocument": map[string]any{"uri": pathURI(yf)}, "range": lspRange{lspPos{4, 1}, lspPos{4, 17}},
		"context": map[string]any{"diagnostics": []any{}, "only": []string{"refactor.rewrite.addTags"}, "triggerKind": 1}})
	var ys []codeAction
	if err := json.Unmarshal(raw, &ys); err != nil {
		t.Fatal(err)
	}
	realigned := false
	for _, a := range ys {
		for _, es := range a.Edit.Changes {
			for _, e := range es {
				realigned = realigned || strings.Contains(e.NewText, "\tA int            `json:\"a\"`\n\tB map[string]int `json:\"b\"`")
			}
		}
	}
	if len(ys) != 1 || !realigned {
		t.Errorf("y.go: got %s, want one action that aligns the tags of A and B", raw)
	}
}
