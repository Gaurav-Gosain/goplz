package goplz

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
)

// TestPrepareRename checks the range and placeholder of prepareRename at
// sixteen positions against the replies of gopls 0.24: null for builtins,
// nil, unsafe, "_", an embedded field away from its declaration blank space and
// a directive; the declared name for a cursor on that name in its doc comment.
// One reply differs on purpose: gopls offers to rename the import name
// fmt, which goplz's rename does not do yet, so goplz replies null.
// A rename started in the doc comment renames the declaration.
func TestPrepareRename(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package p\n\nimport (\n\t\"fmt\"\n\t\"unsafe\"\n)\n\ntype Inner struct{ N int }\n\n// Outer has Inner.\ntype Outer struct {\n\tInner\n\tName string\n}\n\nfunc F(o Outer) int {\n\tx := len(o.Name)\n\t_ = unsafe.Pointer(nil)\n\tfmt.Println(x, o.Inner.N)\n\tvar _ = nil\n\treturn x\n}\n\n// G runs.\n//go:generate echo G\nfunc G() {}\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"p/p.go": src,
	})
	c := startServer(t, env)
	var ini struct {
		Capabilities struct {
			RenameProvider struct {
				PrepareProvider bool `json:"prepareProvider"`
			} `json:"renameProvider"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}}), &ini); err != nil {
		t.Fatal(err)
	}
	if !ini.Capabilities.RenameProvider.PrepareProvider {
		t.Errorf("initialize: renameProvider does not list prepareProvider")
	}
	f := filepath.Join(dir, "p", "p.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
	td := map[string]any{"uri": pathURI(f)}
	for _, tc := range []struct {
		line, char int
		want       string // "line:char-line:char placeholder", or "" for null
	}{
		{16, 1, "16:1-16:2 x"},     // x def
		{20, 8, "20:8-20:9 x"},     // x use
		{16, 6, ""},                // len
		{17, 13, ""},               // unsafe.Pointer
		{18, 1, ""},                // fmt pkgname
		{18, 20, ""},               // embedded use o.Inner
		{11, 2, "11:1-11:6 Inner"}, // embedded decl
		{12, 1, "12:1-12:5 Name"},  // field Name
		{19, 5, ""},                // blank
		{19, 9, ""},                // nil
		{15, 5, "15:5-15:6 F"},     // func F
		{16, 0, ""},                // tab
		{7, 5, "7:5-7:10 Inner"},   // type Inner
		{9, 4, "10:5-10:10 Outer"}, // doc comment Outer
		{24, 19, ""},               // G in a //go:generate directive
		{23, 3, "25:5-25:6 G"},     // G in its doc comment
	} {
		raw := c.call("textDocument/prepareRename", map[string]any{"textDocument": td, "position": lspPos{tc.line, tc.char}})
		got := ""
		if string(raw) != "null" {
			var r struct {
				Range       lspRange `json:"range"`
				Placeholder string   `json:"placeholder"`
			}
			if err := json.Unmarshal(raw, &r); err != nil {
				t.Fatal(err)
			}
			got = fmt.Sprintf("%d:%d-%d:%d %s", r.Range.Start.Line, r.Range.Start.Character, r.Range.End.Line, r.Range.End.Character, r.Placeholder)
		}
		if got != tc.want {
			t.Errorf("prepareRename at %d:%d: got %q, want %q", tc.line, tc.char, got, tc.want)
		}
	}
	var we struct {
		Changes map[string][]textEdit `json:"changes"`
	}
	if err := json.Unmarshal(c.call("textDocument/rename", map[string]any{"textDocument": td, "position": lspPos{9, 4}, "newName": "Wrapper"}), &we); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range we.Changes[pathURI(f)] {
		if e.Range.Start == (lspPos{10, 5}) && e.NewText == "Wrapper" {
			found = true
		}
	}
	if !found {
		t.Errorf("rename in the doc comment of Outer: no edit of the declaration at 10:5: %+v", we.Changes)
	}
}
