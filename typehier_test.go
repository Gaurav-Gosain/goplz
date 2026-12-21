package goplz

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestTypeHierarchyAsGopls: prepare, supertypes and subtypes give the items
// gopls gives (probed against gopls v0.24): the supertypes of a type are
// the interfaces it implements, the subtypes of an interface the types
// that implement it, in any package, without the empty interface.
func TestTypeHierarchyAsGopls(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const srcA = "package a\n\nimport \"fmt\"\n\n// Named has a name.\ntype Named interface {\n\tName() string\n}\n\n// Shape is a named area.\ntype Shape interface {\n\tArea() float64\n\tNamed\n}\n\ntype Circle struct{ R float64 }\n\nfunc (c Circle) Area() float64  { return 3 * c.R * c.R }\nfunc (c Circle) Name() string   { return \"circle\" }\nfunc (c Circle) String() string { return fmt.Sprint(c.R) }\n\ntype Tri struct{ B, H float64 }\n\nfunc (t *Tri) Area() float64 { return t.B * t.H / 2 }\nfunc (t *Tri) Name() string  { return \"tri\" }\n"
	const srcB = "package b\n\nimport \"example.com/m/a\"\n\ntype Sq struct{ S float64 }\n\nfunc (s Sq) Area() float64 { return s.S * s.S }\nfunc (s Sq) Name() string  { return \"sq\" }\n\nfunc F(x a.Shape) float64 { return x.Area() }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": srcA,
		"b/b.go": srcB,
	})
	c := startServer(t, env)
	var init struct {
		Capabilities map[string]any `json:"capabilities"`
	}
	_ = json.Unmarshal(c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}}), &init)
	if init.Capabilities["typeHierarchyProvider"] != true {
		t.Errorf("typeHierarchyProvider = %v", init.Capabilities["typeHierarchyProvider"])
	}
	aFile, bFile := filepath.Join(dir, "a", "a.go"), filepath.Join(dir, "b", "b.go")
	for f, src := range map[string]string{aFile: srcA, bFile: srcB} {
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
	}
	type item struct {
		Name           string   `json:"name"`
		Kind           int      `json:"kind"`
		Detail         string   `json:"detail"`
		URI            string   `json:"uri"`
		Range          lspRange `json:"range"`
		SelectionRange lspRange `json:"selectionRange"`
		Data           any      `json:"data"`
	}
	prepare := func(file, src, needle string, off int) []item {
		var its []item
		_ = json.Unmarshal(c.call("textDocument/prepareTypeHierarchy", map[string]any{"textDocument": map[string]any{"uri": pathURI(file)}, "position": find(t, src, needle, 0, off)}), &its)
		return its
	}
	// names returns "pkg.Name" of the items, sorted; null is nil.
	rel := func(it item, m string) []string {
		raw := c.call("typeHierarchy/"+m, map[string]any{"item": it})
		if string(raw) == "null" {
			return nil
		}
		var its []item
		if err := json.Unmarshal(raw, &its); err != nil {
			t.Fatalf("%s of %s: %v: %s", m, it.Name, err, raw)
		}
		var out []string
		for _, x := range its {
			if x.Range != x.SelectionRange || x.Range.Start.Line == 0 && x.Range.Start.Character == 0 {
				t.Errorf("%s of %s: %s ranges %+v %+v", m, it.Name, x.Name, x.Range, x.SelectionRange)
			}
			out = append(out, x.Detail+"."+x.Name)
		}
		slices.Sort(out)
		return out
	}
	one := func(file, src, needle string, off int) item {
		its := prepare(file, src, needle, off)
		if len(its) != 1 {
			t.Fatalf("prepare at %q: %+v", needle, its)
		}
		return its[0]
	}
	shape := one(aFile, srcA, "Shape interface", 1)
	nameAt := find(t, srcA, "Shape interface", 0, 0)
	if shape.Name != "Shape" || shape.Kind != skInterface || shape.Detail != "example.com/m/a" || shape.URI != pathURI(aFile) ||
		shape.SelectionRange != (lspRange{nameAt, lspPos{nameAt.Line, nameAt.Character + 5}}) || shape.Range != shape.SelectionRange {
		t.Errorf("prepare Shape: %+v", shape)
	}
	if use := one(bFile, srcB, "a.Shape", 3); use.Name != "Shape" || use.URI != pathURI(aFile) {
		t.Errorf("prepare at a use of Shape: %+v", use)
	}
	circle := one(aFile, srcA, "Circle struct", 1)
	if circle.Kind != skClass || circle.Detail != "example.com/m/a" {
		t.Errorf("prepare Circle: %+v", circle)
	}
	m := "example.com/m/"
	for _, tc := range []struct {
		it       item
		rel      string
		want     []string // exactly, or nil for null
		contains bool     // want is a subset (the standard library adds more)
	}{
		{shape, "supertypes", []string{m + "a.Named"}, false},
		{shape, "subtypes", []string{m + "a.Circle", m + "a.Tri", m + "b.Sq"}, false},
		{one(aFile, srcA, "Named interface", 1), "supertypes", nil, false},
		{one(aFile, srcA, "Named interface", 1), "subtypes", []string{m + "a.Circle", m + "a.Shape", m + "a.Tri", m + "b.Sq"}, true},
		{circle, "supertypes", []string{"fmt.Stringer", m + "a.Named", m + "a.Shape"}, true},
		{circle, "subtypes", nil, false},
		{one(aFile, srcA, "Tri struct", 1), "supertypes", []string{m + "a.Named", m + "a.Shape"}, false},
		{one(bFile, srcB, "Sq struct", 1), "supertypes", []string{m + "a.Named", m + "a.Shape"}, false},
	} {
		got := rel(tc.it, tc.rel)
		ok := slices.Equal(got, tc.want)
		if tc.contains {
			ok = true
			for _, w := range tc.want {
				ok = ok && slices.Contains(got, w)
			}
		}
		if !ok {
			t.Errorf("%s of %s: got %q, want %q (contains %v)", tc.rel, tc.it.Name, got, tc.want, tc.contains)
		}
	}
	// Not a type: as gopls, an error.
	for _, needle := range []string{"Area() float64\n\tNamed", "func (c Circle) Name"} {
		if e := c.callErr("textDocument/prepareTypeHierarchy", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": find(t, srcA, needle, 0, 1)}); !strings.Contains(e, "not a type name") {
			t.Errorf("prepare at %q: error %q", needle, e)
		}
	}
}
