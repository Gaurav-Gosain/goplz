package goplz

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// apply applies LSP text edits to text.
func apply(t *testing.T, text string, es []textEdit) string {
	t.Helper()
	b := []byte(text)
	for i := len(es) - 1; i >= 0; i-- {
		e := es[i]
		// Columns are UTF-16 units, as the protocol counts them.
		a := offsetOf(b, e.Range.Start.Line, byteCol(lineAt(b, e.Range.Start.Line), e.Range.Start.Character))
		z := offsetOf(b, e.Range.End.Line, byteCol(lineAt(b, e.Range.End.Line), e.Range.End.Character))
		b = append(b[:a:a], append([]byte(e.NewText), b[z:]...)...)
	}
	return string(b)
}

func TestFormattingOrganizeImports(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const bad = "package b\n\nimport (\n\t\"os\"\n)\n\nfunc F()  string {\nreturn strings.ToUpper(a.Hello())\n}\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": "package a\n\nfunc Hello() string { return \"hi\" }\n",
		"b/b.go": bad,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	bFile := filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": bad}})
	td := map[string]any{"uri": pathURI(bFile)}

	var es []textEdit
	_ = json.Unmarshal(c.call("textDocument/formatting", map[string]any{"textDocument": td, "options": map[string]any{"tabSize": 8, "insertSpaces": false}}), &es)
	if got := apply(t, bad, es); !strings.Contains(got, "func F() string {\n\treturn strings.ToUpper") {
		t.Errorf("formatting:\n%s", got)
	}

	var acts []codeAction
	_ = json.Unmarshal(c.call("textDocument/codeAction", map[string]any{"textDocument": td, "range": lspRange{}, "context": map[string]any{"only": []string{"source.organizeImports"}, "diagnostics": []any{}}}), &acts)
	if len(acts) != 1 {
		t.Fatalf("organize imports: %d actions", len(acts))
	}
	got := apply(t, bad, acts[0].Edit.Changes[pathURI(bFile)])
	want := "import (\n\t\"strings\"\n\n\t\"example.com/m/a\"\n)"
	if !strings.Contains(got, want) || strings.Contains(got, "\"os\"") {
		t.Errorf("organize imports:\n%s\nwant the import block\n%s", got, want)
	}
}

// Organize imports keeps the groups that a file already has, as goimports
// does: a file whose imports are in order needs no edit.
func TestOrganizeImportsKeepsGroups(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package b\n\nimport (\n\t\"strings\"\n\n\t\"example.com/m/a\"\n\n\t\"example.com/m/c\"\n)\n\nvar X = strings.ToUpper(a.Hello() + c.Name)\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": "package a\n\nfunc Hello() string { return \"hi\" }\n",
		"c/c.go": "package c\n\nconst Name = \"c\"\n",
		"b/b.go": src,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	bFile := filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": src}})
	var acts []codeAction
	_ = json.Unmarshal(c.call("textDocument/codeAction", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "range": lspRange{}, "context": map[string]any{"only": []string{"source.organizeImports"}, "diagnostics": []any{}}}), &acts)
	for _, a := range acts {
		if es := a.Edit.Changes[pathURI(bFile)]; len(es) > 0 {
			t.Errorf("organize imports changes a file in order:\n%s", apply(t, src, es))
		}
	}
}
