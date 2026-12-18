package goplz

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestRangeFormatting checks that a range gets the gofmt edits of its own
// lines only: lines outside it stay as they are, a span of changed lines
// that reaches outside the range is left out, and a file that does not
// parse gets null.
func TestRangeFormatting(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package p\n\nfunc a() {\nx := 1\n\t_ = x\n}\n\nfunc b() {\ny := 2\n\t_ = y\n}\n\n\n\nfunc c() {\nu := 1\nv := 2\n\t_, _ = u, v\n}\n"
	const bad = "package p\n\nfunc a( {\nx := 1\n}\n"
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/p\n\ngo 1.22\n", "p.go": src, "bad.go": bad})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	format := func(name, text string, r lspRange) string {
		f := filepath.Join(dir, name)
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": text}})
		raw := c.call("textDocument/rangeFormatting", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}, "range": r, "options": map[string]any{"tabSize": 4, "insertSpaces": false}})
		if string(raw) == "null" {
			return "null"
		}
		var es []textEdit
		if err := json.Unmarshal(raw, &es); err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, e := range es {
			fmt.Fprintf(&b, "%d:%d-%d:%d %q;", e.Range.Start.Line, e.Range.Start.Character, e.Range.End.Line, e.Range.End.Character, e.NewText)
		}
		return b.String()
	}
	for _, tc := range []struct {
		name string
		rng  lspRange
		want string
	}{
		{"func b only", lspRange{lspPos{7, 0}, lspPos{10, 1}}, "8:0-9:0 \"\\ty := 2\\n\";"},
		{"end at column 0 leaves the line out", lspRange{lspPos{7, 0}, lspPos{8, 0}}, ""},
		{"end in the line takes it", lspRange{lspPos{2, 0}, lspPos{3, 2}}, "3:0-4:0 \"\\tx := 1\\n\";"},
		{"nothing to change", lspRange{lspPos{0, 0}, lspPos{2, 5}}, ""},
		{"blank lines collapse", lspRange{lspPos{11, 0}, lspPos{15, 0}}, "12:0-14:0 \"\";"},
		{"a span that reaches outside", lspRange{lspPos{15, 0}, lspPos{15, 3}}, ""},
		{"the whole span", lspRange{lspPos{15, 0}, lspPos{16, 3}}, "15:0-17:0 \"\\tu := 1\\n\\tv := 2\\n\";"},
	} {
		if got := format("p.go", src, tc.rng); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
	if got := format("bad.go", bad, lspRange{lspPos{0, 0}, lspPos{4, 0}}); got != "null" {
		t.Errorf("a file that does not parse: got %s, want null", got)
	}
}
