package goplz

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// actionsIn is the code actions for the range of f, in the form of
// actionsAt.
func actionsIn(t *testing.T, c *client, f string, rng lspRange, only []string) string {
	t.Helper()
	type flat struct {
		Title string  `json:"title"`
		Kind  string  `json:"kind"`
		Edits [][]any `json:"edits"`
	}
	raw := c.call("textDocument/codeAction", map[string]any{
		"textDocument": map[string]any{"uri": pathURI(f)},
		"range":        rng,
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

// TestExtractVariable compares the refactor.extract actions for selected
// expressions with the replies of gopls 0.24 (edits resolved): extract
// variable and constant, and all occurrences in the function. The cases
// cover a name that is taken, a call with two results, the head of an
// if-else chain, a case of a switch with an init, a for condition, an if
// init, a function literal on one line, the file level, and the places
// where gopls offers nothing: a comma-ok map index, the left side of an
// assignment, an import path, and a selection that is not one expression.
func TestExtractVariable(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	// y.go: an occurrence in an inner block before one in the outer block,
	// a for init, a field name that is also the name of a local, and a
	// method name that is also the name of a function.
	const ysrc = "package x\n\nfunc q(a int) int {\n\tif a > 0 {\n\t\tprintln(a * 5)\n\t}\n\treturn a * 5\n}\n\nfunc r(p *struct{ n int }) int {\n\tn := 2\n\tfor j := p.n * 9; j < 3; j++ {\n\t\tprintln(j)\n\t}\n\treturn p.n + n\n}\n\ntype T struct{}\n\nfunc (T) Len() int { return 0 }\n\nfunc Len() int { return 1 }\n\nfunc s(t T) int { return t.Len() }\n"
	const src = "package x\n\nimport \"strings\"\n\nconst k = 3\n\nvar top = strings.Repeat(\"a\", k+1)\n\nfunc f(a, b int) int {\n\tx := a + b*2\n\tif a > 0 {\n\t\treturn a + b*2\n\t} else if b > 1+2 {\n\t\tprintln(a)\n\t}\n\tswitch y := a * 3; y {\n\tcase a + 1:\n\t\tprintln(y)\n\t}\n\tfor i := 0; i < len(\"abc\"); i++ {\n\t\tprintln(i)\n\t}\n\ts, err := g()\n\t_, _ = s, err\n\tnewVar := strings.ToUpper(\"q\")\n\t_ = newVar\n\tm := map[string]int{}\n\tv, ok := m[\"a\"]\n\t_, _ = v, ok\n\tif z := a + 7; z > 0 {\n\t\tprintln(z + 7)\n\t}\n\tx = b * 2\n\treturn x + a*b\n}\n\nfunc g() (string, error) { return \"\", nil }\n\nfunc h(p *struct{ n int }) {\n\tp.n = p.n + 1\n\tfn := func(c int) int { return c * 2 }\n\t_ = fn\n\tprintln(len(strings.Fields(\" a b \")))\n}\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/x\n\ngo 1.24\n",
		"x.go":   src,
		"y.go":   ysrc,
	})
	f := filepath.Join(dir, "x.go")
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
	for _, w := range []struct {
		line, col, eline, ecol int
		want                   string
	}{
		{6, 30, 6, 33, `[{"title":"Extract constant","kind":"refactor.extract.constant","edits":[[6,0,6,0,"const newConst = k + 1\n"],[6,30,6,33,"newConst"]]}]`},
		{9, 10, 9, 13, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[9,1,9,1,"newVar1 := b * 2\n\t"],[9,10,9,13,"newVar1"]]},{"title":"Extract 3 occurrences of b*2","kind":"refactor.extract.variable-all","edits":[[9,1,9,1,"newVar1 := b * 2\n\t"],[9,10,9,13,"newVar1"],[11,13,11,16,"newVar1"],[32,5,32,10,"newVar1"]]}]`},
		{9, 6, 9, 13, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[9,1,9,1,"newVar1 := a + b*2\n\t"],[9,6,9,13,"newVar1"]]},{"title":"Extract 2 occurrences of a + b*2","kind":"refactor.extract.variable-all","edits":[[9,1,9,1,"newVar1 := a + b*2\n\t"],[9,6,9,13,"newVar1"],[11,9,11,16,"newVar1"]]}]`},
		{11, 13, 11, 16, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[11,2,11,2,"newVar1 := b * 2\n\t\t"],[11,13,11,16,"newVar1"]]},{"title":"Extract 3 occurrences of b*2","kind":"refactor.extract.variable-all","edits":[[9,1,9,1,"newVar1 := b * 2\n\t"],[9,10,9,13,"newVar1"],[11,13,11,16,"newVar1"],[32,5,32,10,"newVar1"]]}]`},
		{12, 15, 12, 18, `[{"title":"Extract constant","kind":"refactor.extract.constant","edits":[[10,1,10,1,"const newConst = 1 + 2\n\t"],[12,15,12,18,"newConst"]]}]`},
		{12, 11, 12, 12, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[10,1,10,1,"newVar1 := b\n\t"],[12,11,12,12,"newVar1"]]},{"title":"Extract 5 occurrences of b","kind":"refactor.extract.variable-all","edits":[[9,1,9,1,"newVar1 := b\n\t"],[9,10,9,11,"newVar1"],[11,13,11,14,"newVar1"],[12,11,12,12,"newVar1"],[32,5,32,6,"newVar1"],[33,14,33,15,"newVar1"]]}]`},
		{16, 6, 16, 11, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[15,1,15,1,"newVar1 := a + 1\n\t"],[16,6,16,11,"newVar1"]]}]`},
		{19, 17, 19, 27, `[{"title":"Extract constant","kind":"refactor.extract.constant","edits":[[19,1,19,1,"const newConst = len(\"abc\")\n\t"],[19,17,19,27,"newConst"]]}]`},
		{22, 11, 22, 14, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[22,1,22,1,"newVar1, newVar2 := g()\n\t"],[22,11,22,14,"newVar1, newVar2"]]}]`},
		{24, 11, 24, 31, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[24,1,24,1,"newVar1 := strings.ToUpper(\"q\")\n\t"],[24,11,24,31,"newVar1"]]}]`},
		{27, 10, 27, 16, `[]`},
		{30, 10, 30, 15, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[30,2,30,2,"newVar1 := z + 7\n\t\t"],[30,10,30,15,"newVar1"]]}]`},
		{30, 14, 30, 15, `[{"title":"Extract constant","kind":"refactor.extract.constant","edits":[[30,2,30,2,"const newConst = 7\n\t\t"],[30,14,30,15,"newConst"]]},{"title":"Extract 2 occurrences of const expression: 7","kind":"refactor.extract.constant-all","edits":[[29,1,29,1,"const newConst = 7\n\t"],[29,13,29,14,"newConst"],[30,14,30,15,"newConst"]]}]`},
		{29, 9, 29, 14, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[29,1,29,1,"newVar1 := a + 7\n\t"],[29,9,29,14,"newVar1"]]}]`},
		{32, 5, 32, 10, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[32,1,32,1,"newVar1 := b * 2\n\t"],[32,5,32,10,"newVar1"]]},{"title":"Extract 3 occurrences of b*2","kind":"refactor.extract.variable-all","edits":[[9,1,9,1,"newVar1 := b * 2\n\t"],[9,10,9,13,"newVar1"],[11,13,11,16,"newVar1"],[32,5,32,10,"newVar1"]]}]`},
		{39, 1, 39, 4, `[]`},
		{39, 7, 39, 10, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[39,1,39,1,"newVar := p.n\n\t"],[39,7,39,10,"newVar"]]}]`},
		{40, 32, 40, 37, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[40,25,40,25,"newVar := c * 2\n\t"],[40,32,40,37,"newVar"]]}]`},
		{42, 13, 42, 36, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[42,1,42,1,"newVar := strings.Fields(\" a b \")\n\t"],[42,13,42,36,"newVar"]]}]`},
		{42, 13, 42, 27, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[42,1,42,1,"newVar := strings.Fields\n\t"],[42,13,42,27,"newVar"]]}]`},
		{2, 7, 2, 16, `[]`},
		{4, 10, 4, 11, `[{"title":"Extract constant","kind":"refactor.extract.constant","edits":[[4,0,4,0,"const newConst = 3\n"],[4,10,4,11,"newConst"]]}]`},
		{33, 8, 33, 13, `[]`},
		{9, 1, 9, 2, `[]`},
	} {
		rng := lspRange{lspPos{w.line, w.col}, lspPos{w.eline, w.ecol}}
		if got := actionsIn(t, c, f, rng, []string{"refactor.extract"}); got != w.want {
			t.Errorf("%d:%d-%d:%d:\n got %s\nwant %s", w.line, w.col, w.eline, w.ecol, got, w.want)
		}
	}
	yf := filepath.Join(dir, "y.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(yf), "languageId": "go", "version": 1, "text": ysrc}})
	for _, w := range []struct {
		line, col, eline, ecol int
		want                   string
	}{
		{6, 8, 6, 13, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[6,1,6,1,"newVar := a * 5\n\t"],[6,8,6,13,"newVar"]]},{"title":"Extract 2 occurrences of a * 5","kind":"refactor.extract.variable-all","edits":[[3,1,3,1,"newVar := a * 5\n\t"],[4,10,4,15,"newVar"],[6,8,6,13,"newVar"]]}]`},
		{4, 10, 4, 15, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[4,2,4,2,"newVar := a * 5\n\t\t"],[4,10,4,15,"newVar"]]},{"title":"Extract 2 occurrences of a * 5","kind":"refactor.extract.variable-all","edits":[[3,1,3,1,"newVar := a * 5\n\t"],[4,10,4,15,"newVar"],[6,8,6,13,"newVar"]]}]`},
		{11, 10, 11, 17, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[11,1,11,1,"newVar := p.n * 9\n\t"],[11,10,11,17,"newVar"]]}]`},
		{14, 10, 14, 11, `[]`},
		{14, 8, 14, 15, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[14,1,14,1,"newVar := p.n + n\n\t"],[14,8,14,15,"newVar"]]}]`},
		{14, 14, 14, 15, `[{"title":"Extract variable","kind":"refactor.extract.variable","edits":[[14,1,14,1,"newVar := n\n\t"],[14,14,14,15,"newVar"]]}]`},
		// (no type for the name of a method; gopls 0.24 records none)
		{23, 27, 23, 30, `[]`},
	} {
		rng := lspRange{lspPos{w.line, w.col}, lspPos{w.eline, w.ecol}}
		if got := actionsIn(t, c, yf, rng, []string{"refactor.extract"}); got != w.want {
			t.Errorf("y.go %d:%d-%d:%d:\n got %s\nwant %s", w.line, w.col, w.eline, w.ecol, got, w.want)
		}
	}
	// The only filter selects one kind.
	rng := lspRange{lspPos{9, 10}, lspPos{9, 13}}
	if got := actionsIn(t, c, f, rng, []string{"refactor.extract.variable-all"}); !strings.Contains(got, "Extract 3 occurrences") || strings.Contains(got, "\"Extract variable\"") {
		t.Errorf("only variable-all: got %s", got)
	}
	if got := actionsIn(t, c, f, rng, []string{"refactor.rewrite"}); got != "[]" {
		t.Errorf("only refactor.rewrite: got %s, want no extract actions", got)
	}
}
