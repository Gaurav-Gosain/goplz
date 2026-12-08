package goplz

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// findU is find with the column in UTF-16 units.
func findU(t *testing.T, text, needle string, n, off int) lspPos {
	t.Helper()
	p := find(t, text, needle, n, off)
	p.Character = utf16Col(lineAt([]byte(text), p.Line), p.Character)
	return p
}

func TestQuickFixesFillStruct(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	// Text before the positions is not ASCII: columns are UTF-16 units.
	const src = "package b\n\nimport (\n\t\"os\"\n\n\t\"example.com/m/a\"\n)\n\nfunc F() string {\n\t/* é😀 */ v := a.T{}\n\t_ = v\n\treturn \"é😀\" + strings.ToUpper(\"x\")\n}\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": "package a\n\ntype T struct {\n\tA    int\n\tB    string\n\tP    *T\n\tL    []int\n\thide bool\n}\n",
		"b/b.go": src,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	bFile := filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": src}})
	td := map[string]any{"uri": pathURI(bFile)}
	actions := func(at lspPos, only ...string) []codeAction {
		var acts []codeAction
		ctx := map[string]any{"diagnostics": []any{}}
		if len(only) > 0 {
			ctx["only"] = only
		}
		_ = json.Unmarshal(c.call("textDocument/codeAction", map[string]any{"textDocument": td, "range": lspRange{at, at}, "context": ctx}), &acts)
		return acts
	}
	byTitle := func(acts []codeAction, title string) *codeAction {
		for i := range acts {
			if acts[i].Title == title {
				return &acts[i]
			}
		}
		var got []string
		for _, a := range acts {
			got = append(got, a.Kind+" "+a.Title)
		}
		t.Fatalf("no action %q in %q", title, got)
		return nil
	}

	// Add the missing import.
	a := byTitle(actions(findU(t, src, "strings.", 0, 2), "quickfix"), "Add import: \"strings\"")
	if !a.IsPreferred || a.Kind != "quickfix" || len(a.Diagnostics) != 1 {
		t.Errorf("add import: %+v", a)
	}
	got := apply(t, src, a.Edit.Changes[pathURI(bFile)])
	if want := "import (\n\t\"os\"\n\t\"strings\"\n\n\t\"example.com/m/a\"\n)"; !strings.Contains(got, want) {
		t.Errorf("add import:\n%s", got)
	}

	// Remove the unused import.
	a = byTitle(actions(find(t, src, "\"os\"", 0, 1), "quickfix"), "Remove import: \"os\"")
	got = apply(t, src, a.Edit.Changes[pathURI(bFile)])
	if strings.Contains(got, "\"os\"") || !strings.Contains(got, "\"example.com/m/a\"") || !strings.HasSuffix(got, "return \"é😀\" + strings.ToUpper(\"x\")\n}\n") {
		t.Errorf("remove import:\n%s", got)
	}

	// Fill the struct literal: the exported fields of another package.
	a = byTitle(actions(findU(t, src, "a.T{}", 0, 3), "refactor.rewrite"), "Fill a.T")
	got = apply(t, src, a.Edit.Changes[pathURI(bFile)])
	if want := "\t/* é😀 */ v := a.T{\n\t\tA: 0,\n\t\tB: \"\",\n\t\tP: nil,\n\t\tL: nil,\n\t}\n"; !strings.Contains(got, want) {
		t.Errorf("fill struct:\n%s", got)
	}

	// Every kind without a filter; nothing to fill outside a literal.
	all := actions(findU(t, src, "strings.", 0, 2))
	byTitle(all, "Organize Imports")
	for _, a := range all {
		if a.Kind == "refactor.rewrite.fillStruct" {
			t.Errorf("fill struct outside a literal: %+v", a)
		}
	}
}

func TestAnalyzerFixAction(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package b\n\nfunc F() int {\n\tx := 1\n\tx = x\n\treturn x\n}\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"b/b.go": src,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	bFile := filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": src}})
	c.waitDiags(bFile, func(ds []map[string]any) bool {
		for _, d := range ds {
			if strings.Contains(d["message"].(string), "self-assignment") {
				return true
			}
		}
		return false
	})
	at := find(t, src, "x = x", 0, 0)
	var acts []codeAction
	_ = json.Unmarshal(c.call("textDocument/codeAction", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "range": lspRange{at, at}, "context": map[string]any{"only": []string{"quickfix"}, "diagnostics": []any{}}}), &acts)
	if len(acts) != 1 {
		t.Fatalf("actions: %+v", acts)
	}
	got := apply(t, src, acts[0].Edit.Changes[pathURI(bFile)])
	if strings.Contains(got, "x = x") {
		t.Errorf("%s:\n%s", acts[0].Title, got)
	}
}
