package goplz

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestCompletionAsGopls: snippet, postfix, deep and keyword completions as
// gopls gives them, ranked by the expected type of the place, and literal candidates
// (T{}, make, func) and append statements, as gopls gives them. testdata/completion_gopls.json holds gopls's items at
// fixed places of a fixture (probes lsp-cp9 to lsp-cp12). Each gopls item must come from
// goplz with the same kind, detail and snippet format, the same text after
// its edits, and in the same order. goplz may give more items. The data
// leaves out gopls's items for packages of the probe's module cache (the
// test module requires nothing), and at the literal places all packages the
// file does not import: gopls picks them from its module graph.
func TestCompletionAsGopls(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	b, err := os.ReadFile("testdata/completion_gopls.json")
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Files map[string]string // files of the fixture with no case in them
		Cases []struct {
			Name, File, Text, Needle string
			Offset                   int
			Items                    []wantItem
		}
	}
	if err := json.Unmarshal(b, &data); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n"}
	for name, text := range data.Files {
		files["c/"+name] = text
	}
	for _, tc := range data.Cases {
		files["c/"+tc.File] = tc.Text
	}
	dir := writeTree(t, files)
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{
		"textDocument": map[string]any{"completion": map[string]any{"completionItem": map[string]any{"snippetSupport": true}}}}})
	for _, tc := range data.Cases {
		file := filepath.Join(dir, "c", tc.File)
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(file), "languageId": "go", "version": 1, "text": tc.Text}})
	}
	for _, tc := range data.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			file := filepath.Join(dir, "c", tc.File)
			at := find(t, tc.Text, tc.Needle, 0, tc.Offset)
			var res struct{ Items []wantItem }
			_ = json.Unmarshal(c.call("textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": pathURI(file)}, "position": at}), &res)
			got := map[string]wantItem{}
			var order []string
			for _, it := range res.Items {
				k := it.Label + "\x00" + it.Detail
				if _, dup := got[k]; !dup {
					got[k] = it
					order = append(order, k)
				}
			}
			last := -1
			for _, w := range tc.Items {
				k := w.Label + "\x00" + w.Detail
				g, ok := got[k]
				if !ok {
					t.Errorf("no item %q (%s); goplz gives %q", w.Label, w.Detail, labels(res.Items))
					continue
				}
				if g.Kind != w.Kind || g.InsertTextFormat != w.InsertTextFormat {
					t.Errorf("%q: kind %d format %d, gopls %d %d", w.Label, g.Kind, g.InsertTextFormat, w.Kind, w.InsertTextFormat)
				}
				if gt, wt := applyItem(tc.Text, g), applyItem(tc.Text, w); gt != wt {
					t.Errorf("%q: text after the edits:\n%s\ngopls:\n%s", w.Label, gt, wt)
				}
				i := indexOf(order, k)
				if i < last {
					t.Errorf("%q comes before an item that gopls puts first: goplz order %q", w.Label, labels(res.Items))
				}
				last = max(last, i)
			}
		})
	}
}

type wantItem struct {
	Label            string     `json:"label"`
	Kind             int        `json:"kind"`
	Detail           string     `json:"detail"`
	InsertTextFormat int        `json:"insertTextFormat"`
	TextEdit         *textEdit  `json:"textEdit"`
	Additional       []textEdit `json:"additionalTextEdits"`
}

func labels(its []wantItem) []string {
	var out []string
	for _, it := range its {
		out = append(out, it.Label)
	}
	return out
}

func indexOf(xs []string, x string) int {
	for i, y := range xs {
		if y == x {
			return i
		}
	}
	return -1
}

// applyItem returns text with the item's edits applied. The fixture is
// ASCII: a character offset is a byte offset.
func applyItem(text string, it wantItem) string {
	es := append([]textEdit{}, it.Additional...)
	if it.TextEdit != nil {
		es = append(es, *it.TextEdit)
	}
	off := func(p lspPos) int { return offsetOf([]byte(text), p.Line, p.Character) }
	sort.SliceStable(es, func(i, j int) bool { return off(es[i].Range.Start) > off(es[j].Range.Start) })
	for _, e := range es {
		text = text[:off(e.Range.Start)] + e.NewText + text[off(e.Range.End):]
	}
	return strings.TrimSpace(text)
}
