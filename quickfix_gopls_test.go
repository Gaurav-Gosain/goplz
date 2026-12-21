package goplz

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// TestQuickFixesAsGopls: the quick fixes gopls offers for undeclared names,
// missing methods and missing return values, with the same titles and the
// same text after the edit (probed against gopls v0.24).
func TestQuickFixesAsGopls(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package a\n\nimport \"errors\"\n\ntype Shape interface {\n\tArea() float64\n\tName() string\n}\n\ntype Circle struct{ R float64 }\n\ntype Tri struct{ B, H float64 }\n\nfunc (t *Tri) Name() string { return \"tri\" }\n\ntype T struct{}\n\nfunc takeString(s string) {}\n\nfunc use() int {\n\t_ = undeclaredThing\n\tn := 1 + undeclaredNum\n\ttakeString(undeclaredArg)\n\tk := 2\n\tundeclaredFn(k, \"x\")\n\treturn n + k\n}\n\nvar _ Shape = Circle{}\nvar _ Shape = &Tri{}\n\nfunc fa() (int, error) {\n\terr := errors.New(\"x\")\n\t_ = err\n\treturn // A\n}\n\nfunc fb() (string, *T) {\n\treturn // B\n}\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/q.go": src,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	file := filepath.Join(dir, "a", "q.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(file), "languageId": "go", "version": 1, "text": src}})
	td := map[string]any{"uri": pathURI(file)}
	for _, tc := range []struct{ needle, title, want string }{
		{"undeclaredThing", "Create variable undeclaredThing", "\tvar undeclaredThing any\n\t_ = undeclaredThing\n"},
		{"undeclaredNum", "Create variable undeclaredNum", "\tvar undeclaredNum int\n\tn := 1 + undeclaredNum\n"},
		{"undeclaredArg", "Create variable undeclaredArg", "\tvar undeclaredArg string\n\ttakeString(undeclaredArg)\n"},
		{"undeclaredFn", "Create function undeclaredFn", "\treturn n + k\n}\n\nfunc undeclaredFn(k int, s string) {\n\tpanic(\"unimplemented\")\n}\n"},
		{"Circle{}", "Declare missing methods of Shape", "type Circle struct{ R float64 }\n\n// Area implements [Shape].\nfunc (c Circle) Area() float64 {\n\tpanic(\"unimplemented\")\n}\n\n// Name implements [Shape].\nfunc (c Circle) Name() string {\n\tpanic(\"unimplemented\")\n}\n"},
		// The cursor on Tri: the error is at &, the fix is for &Tri{}.
		{"&Tri{}", "Declare missing methods of Shape", "type Tri struct{ B, H float64 }\n\n// Area implements [Shape].\nfunc (t *Tri) Area() float64 {\n\tpanic(\"unimplemented\")\n}\n"},
		{"return // A", "Fill in return values", "\treturn 0, err // A\n"},
		{"return // B", "Fill in return values", "\treturn \"\", nil // B\n"},
	} {
		at := find(t, src, tc.needle, 0, 2)
		var acts []codeAction
		// The type check is in the background: ask until the fix is there.
		var a *codeAction
		for i := 0; i < 100 && a == nil; i++ {
			acts = nil
			_ = json.Unmarshal(c.call("textDocument/codeAction", map[string]any{"textDocument": td, "range": lspRange{at, at}, "context": map[string]any{"diagnostics": []any{}, "only": []string{"quickfix"}}}), &acts)
			for j := range acts {
				if acts[j].Title == tc.title {
					a = &acts[j]
				}
			}
		}
		if a == nil {
			var got []string
			for _, x := range acts {
				got = append(got, x.Title)
			}
			t.Errorf("%s: no %q in %q", tc.needle, tc.title, got)
			continue
		}
		if a.Kind != "quickfix" {
			t.Errorf("%s: kind %q", tc.needle, a.Kind)
		}
		if got := apply(t, src, a.Edit.Changes[pathURI(file)]); !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want the text to contain\n%s\ngot\n%s", tc.needle, tc.title, tc.want, got)
		}
	}
}
