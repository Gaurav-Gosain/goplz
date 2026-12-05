package golsp

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// find returns the position of the n-th (0-based) occurrence of needle in
// text, plus off bytes.
func find(t *testing.T, text, needle string, n, off int) lspPos {
	t.Helper()
	i := -1
	for range n + 1 {
		j := strings.Index(text[i+1:], needle)
		if j < 0 {
			t.Fatalf("no occurrence %d of %q", n, needle)
		}
		i += j + 1
	}
	i += off
	line := strings.Count(text[:i], "\n")
	col := i - (strings.LastIndex(text[:i], "\n") + 1)
	return lspPos{line, col}
}

const xA = `package a

// Shape has an area.
type Shape interface {
	Area() int
}

// Sq is a square.
type Sq struct{ N int }

func (s Sq) Area() int { return s.N * s.N }

func Use(s Shape) int { return s.Area() + helper() }
`

const xA2 = `package a

// helper is unexported and used in a file that is not open.
func helper() int { return 1 }

var _ = helper
`

const xB = `package b

import "example.com/m/a"

type Circle struct{ R int }

func (c *Circle) Area() int { return 3 * c.R * c.R }

func F() int { return a.Use(a.Sq{N: 2}) + a.Use(&Circle{R: 1}) }
`

const xBTest = `package b

import (
	"testing"

	"example.com/m/a"
)

func TestF(t *testing.T) {
	_ = a.Sq{N: 1}.Area()
	_ = F()
}
`

const xBX = `package b_test

import "example.com/m/b"

var _ = b.F()
`

const xC = `package c

import "example.com/m/a"

var X = a.Use
`

func TestCrossPackage(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{
		"go.mod":       "module example.com/m\n\ngo 1.22\n",
		"a/a.go":       xA,
		"a/a2.go":      xA2,
		"b/b.go":       xB,
		"b/b_test.go":  xBTest,
		"b/bx_test.go": xBX,
		"c/c.go":       xC,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile, bFile := filepath.Join(dir, "a", "a.go"), filepath.Join(dir, "b", "b.go")
	for _, f := range []struct{ path, text string }{{aFile, xA}, {bFile, xB}} {
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f.path), "languageId": "go", "version": 1, "text": f.text}})
	}
	at := func(file string, p lspPos) map[string]any {
		return map[string]any{"textDocument": map[string]any{"uri": pathURI(file)}, "position": p, "context": map[string]any{"includeDeclaration": true}}
	}
	show := func(locs []location) []string {
		var out []string
		for _, l := range locs {
			rel, _ := filepath.Rel(dir, uriPath(l.URI))
			out = append(out, rel+":"+itoa(l.Range.Start.Line)+":"+itoa(l.Range.Start.Character))
		}
		sort.Strings(out)
		return out
	}
	check := func(what string, got []string, want ...string) {
		t.Helper()
		sort.Strings(want)
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s:\n got  %v\n want %v", what, got, want)
		}
	}
	p := func(text, needle string, n, off int) string {
		q := find(t, text, needle, n, off)
		return itoa(q.Line) + ":" + itoa(q.Character)
	}

	// References of a.Use from package b: its declaration, two uses in b,
	// one in c (a package that is not open).
	var locs []location
	_ = json.Unmarshal(c.call("textDocument/references", at(bFile, find(t, xB, "Use", 0, 0))), &locs)
	check("references of a.Use", show(locs),
		"a/a.go:"+p(xA, "Use", 0, 0), "b/b.go:"+p(xB, "Use", 0, 0), "b/b.go:"+p(xB, "Use", 1, 0), "c/c.go:"+p(xC, "Use", 0, 0))

	// Definition from an external test package, and references into it.
	bxFile := filepath.Join(dir, "b", "bx_test.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bxFile), "languageId": "go", "version": 1, "text": xBX}})
	locs = nil
	_ = json.Unmarshal(c.call("textDocument/definition", at(bxFile, find(t, xBX, "F()", 0, 0))), &locs)
	check("definition of b.F from b_test", show(locs), "b/b.go:"+p(xB, "F()", 0, 0))
	locs = nil
	_ = json.Unmarshal(c.call("textDocument/references", at(bFile, find(t, xB, "F()", 0, 0))), &locs)
	check("references of b.F", show(locs), "b/b.go:"+p(xB, "F()", 0, 0), "b/b_test.go:"+p(xBTest, "F()", 0, 0), "b/bx_test.go:"+p(xBX, "F()", 0, 0))

	// References of an unexported function from a file that is not open.
	locs = nil
	_ = json.Unmarshal(c.call("textDocument/references", at(aFile, find(t, xA, "helper", 0, 0))), &locs)
	check("references of helper", show(locs), "a/a.go:"+p(xA, "helper", 0, 0), "a/a2.go:"+p(xA2, "helper", 1, 0), "a/a2.go:"+p(xA2, "helper", 2, 0))

	// Rename also renames the name in the doc comment of the declaration.
	var we0 struct {
		Changes map[string][]textEdit
	}
	r0 := at(aFile, find(t, xA, "helper", 0, 0))
	r0["newName"] = "assist"
	_ = json.Unmarshal(c.call("textDocument/rename", r0), &we0)
	var e0 []string
	for uri, es := range we0.Changes {
		rel, _ := filepath.Rel(dir, uriPath(uri))
		for _, e := range es {
			e0 = append(e0, rel+":"+itoa(e.Range.Start.Line)+":"+itoa(e.Range.Start.Character))
		}
	}
	sort.Strings(e0)
	check("rename of helper", e0, "a/a.go:"+p(xA, "helper", 0, 0), "a/a2.go:"+p(xA2, "helper", 0, 0), "a/a2.go:"+p(xA2, "helper", 1, 0), "a/a2.go:"+p(xA2, "helper", 2, 0))

	// References of Sq.Area: its declaration and the call in a test file.
	locs = nil
	_ = json.Unmarshal(c.call("textDocument/references", at(aFile, find(t, xA, "Area", 1, 0))), &locs)
	// As gopls: with the calls of the interface method it implements, but
	// not that method's declaration.
	check("references of Sq.Area", show(locs), "a/a.go:"+p(xA, "Area", 1, 0), "a/a.go:"+p(xA, "Area", 2, 0), "b/b_test.go:"+p(xBTest, "Area", 0, 0))

	// Implementations of Shape: Sq and Circle.
	locs = nil
	_ = json.Unmarshal(c.call("textDocument/implementation", at(aFile, find(t, xA, "Shape", 1, 0))), &locs)
	check("implementations of Shape", show(locs), "a/a.go:"+p(xA, "Sq", 1, 0), "b/b.go:"+p(xB, "Circle", 0, 0))

	// Implementations of Shape.Area: the two methods.
	locs = nil
	_ = json.Unmarshal(c.call("textDocument/implementation", at(aFile, find(t, xA, "Area", 0, 0))), &locs)
	check("implementations of Shape.Area", show(locs), "a/a.go:"+p(xA, "Area", 1, 0), "b/b.go:"+p(xB, "Area", 0, 0))

	// Rename of the interface method renames the implementations and every call.
	var we struct {
		Changes map[string][]textEdit
	}
	r := at(aFile, find(t, xA, "Area", 0, 0))
	r["newName"] = "Size"
	_ = json.Unmarshal(c.call("textDocument/rename", r), &we)
	var edits []string
	for uri, es := range we.Changes {
		rel, _ := filepath.Rel(dir, uriPath(uri))
		for _, e := range es {
			if e.NewText != "Size" {
				t.Errorf("edit text %q", e.NewText)
			}
			edits = append(edits, rel+":"+itoa(e.Range.Start.Line)+":"+itoa(e.Range.Start.Character))
		}
	}
	sort.Strings(edits)
	check("rename of Shape.Area", edits,
		"a/a.go:"+p(xA, "Area", 0, 0), "a/a.go:"+p(xA, "Area", 1, 0), "a/a.go:"+p(xA, "Area", 2, 0),
		"b/b.go:"+p(xB, "Area", 0, 0), "b/b_test.go:"+p(xBTest, "Area", 0, 0))

	// A rename into a name that the type already has is refused.
	r = at(aFile, find(t, xA, "N int", 0, 0))
	r["newName"] = "Area"
	if res := c.callErr("textDocument/rename", r); res == "" || !strings.Contains(res, "conflicts") {
		t.Errorf("rename of Sq.N to Area: error %q", res)
	}
}

func TestSymbolsCompletion(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{
		"go.mod":  "module example.com/m\n\ngo 1.22\n",
		"a/a.go":  xA,
		"a/a2.go": xA2,
		"b/b.go":  xB,
		"c/c.go":  xC,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile, bFile := filepath.Join(dir, "a", "a.go"), filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": xA}})

	var ds []docSymbol
	_ = json.Unmarshal(c.call("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}}), &ds)
	var names []string
	for _, d := range ds {
		names = append(names, d.Name)
	}
	if got := strings.Join(names, " "); got != "Shape Sq (Sq).Area Use" {
		t.Errorf("document symbols: %s", got)
	}

	var ws []symInfo
	_ = json.Unmarshal(c.call("workspace/symbol", map[string]any{"query": "Circ"}), &ws)
	if len(ws) == 0 || ws[0].Name != "Circle" || uriPath(ws[0].Location.URI) != bFile {
		t.Errorf("workspace symbol Circ: %+v", ws)
	}

	// Completion after "a." in b, with an unsaved edit.
	src := strings.Replace(xB, "func F() int {", "func G() { a.U }\n\nfunc F() int {", 1)
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": src}})
	var cl struct{ Items []compItem }
	_ = json.Unmarshal(c.call("textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, src, "a.U", 0, 3)}), &cl)
	if len(cl.Items) == 0 || cl.Items[0].Label != "Use" {
		t.Errorf("completion of a.U: %+v", cl.Items)
	}
	// Members of a value.
	src2 := strings.Replace(xB, "func F() int {", "func G(c *Circle) { c. }\n\nfunc F() int {", 1)
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "version": 2}, "contentChanges": []any{map[string]any{"text": src2}}})
	cl.Items = nil
	_ = json.Unmarshal(c.call("textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, src2, "c. }", 0, 2)}), &cl)
	var labels []string
	for _, it := range cl.Items {
		labels = append(labels, it.Label)
	}
	sort.Strings(labels)
	if got := strings.Join(labels, " "); got != "Area R" {
		t.Errorf("completion of c.: %s", got)
	}
}

// TestWorkspaceModules checks that references reach every module of a
// go.work workspace.
func TestWorkspaceModules(t *testing.T) {
	env := testEnv(t)
	for i, e := range env {
		if e == "GOWORK=off" {
			env[i] = "GOWORK="
		}
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{
		"go.work":    "go 1.22\n\nuse (\n\t.\n\t./e2e\n)\n",
		"go.mod":     "module example.com/m\n\ngo 1.22\n",
		"a/a.go":     "package a\n\nfunc Hello() int { return 1 }\n",
		"e2e/go.mod": "module example.com/e2e\n\ngo 1.22\n\nrequire example.com/m v0.0.0\n",
		"e2e/x.go":   "package e2e\n\nimport \"example.com/m/a\"\n\nvar X = a.Hello()\n",
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile := filepath.Join(dir, "a", "a.go")
	text := "package a\n\nfunc Hello() int { return 1 }\n"
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": text}})
	var locs []location
	_ = json.Unmarshal(c.call("textDocument/references", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": lspPos{2, 5}, "context": map[string]any{"includeDeclaration": true}}), &locs)
	var got []string
	for _, l := range locs {
		rel, _ := filepath.Rel(dir, uriPath(l.URI))
		got = append(got, rel+":"+itoa(l.Range.Start.Line)+":"+itoa(l.Range.Start.Character))
	}
	sort.Strings(got)
	if strings.Join(got, " ") != "a/a.go:2:5 e2e/x.go:4:10" {
		t.Errorf("references of Hello across workspace modules: %v", got)
	}
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}
