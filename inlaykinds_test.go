package goplz

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestInlayHintKinds turns on all eight kinds of the gopls "hints" setting
// and compares the hints of one file with the reply of gopls 0.24 (as a
// sorted list: gopls orders kinds at random). Without the setting the
// three kinds goplz always showed stay on; an empty setting turns all off.
func TestInlayHintKinds(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package h\n\nimport (\n\t\"bytes\"\n\t\"errors\"\n\t\"fmt\"\n\t\"os\"\n)\n\ntype Inner struct{ N int }\n\ntype Outer struct {\n\tInner\n\tName string\n\tTags []string\n}\n\nconst (\n\tA = 1\n\tB = A * 2\n\tC\n\tD, E = \"x\", true\n\tG    = !E\n)\n\nconst Long = \"a very long constant string value that is cut\"\n\nvar v = Outer{Name: \"n\"}\nvar w, z = 1, \"s\"\n\nfunc Map[K comparable, V any](m map[K]V, k K) V { return m[k] }\n\nfunc Pair[A, B any](a A, b B) {}\n\nfunc mayFail() error { return errors.New(\"x\") }\n\nfunc two() (int, error) { return 0, nil }\n\nfunc F() {\n\t_ = Map(map[string]int{}, \"k\")\n\tPair[int](1, \"s\")\n\tPair(1.5, 'r')\n\tmayFail()\n\tmayFail() // ignore error\n\ttwo()\n\tfmt.Println(1)\n\tvar b bytes.Buffer\n\tb.WriteString(\"x\")\n\tos.Remove(\"x\")\n\to := Outer{Inner{1}, \"x\", nil}\n\tp := &Outer{N: 2}\n\tps := []*Outer{{Name: \"q\"}, {}}\n\tm := map[string]Inner{\"a\": {3}}\n\t_, _, _, _ = o, p, ps, m\n\t_ = v\n\t_, _ = w, z\n}\n\nvar long = map[string]map[string]map[int]Outer{}\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/h\n\ngo 1.22\n",
		"h/h.go": src,
	})
	f := filepath.Join(dir, "h", "h.go")
	hints := func(opts map[string]any) []string {
		c := startServer(t, env)
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}, "initializationOptions": opts})
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
		var hs []inlayHint
		if err := json.Unmarshal(c.call("textDocument/inlayHint", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}, "range": lspRange{lspPos{0, 0}, lspPos{60, 0}}}), &hs); err != nil {
			t.Fatal(err)
		}
		var l []string
		for _, h := range hs {
			s := fmt.Sprintf("%d:%d %q k%d", h.Position.Line, h.Position.Character, h.Label, h.Kind)
			if h.PaddingLeft {
				s += " L"
			}
			if h.PaddingRight {
				s += " R"
			}
			if len(h.TextEdits) > 0 {
				var es []string
				for _, e := range h.TextEdits {
					es = append(es, fmt.Sprintf("%d:%d+%s", e.Range.Start.Line, e.Range.Start.Character, e.NewText))
				}
				s += " E[" + strings.Join(es, ",") + "]"
			}
			l = append(l, s)
		}
		slices.Sort(l)
		return l
	}
	all := map[string]bool{}
	for k := range hintNames {
		all[k] = true
	}
	want := []string{
		"19:10 \"= 2\" k0 L",
		"20:2 \"= 2\" k0 L",
		"27:5 \"Outer\" k1 L",
		"28:5 \"int\" k1 L",
		"28:8 \"string\" k1 L",
		"34:41 \"text:\" k2 R",
		"39:27 \"k:\" k2 R",
		"39:8 \"[string, int]\" k1",
		"39:9 \"m:\" k2 R",
		"40:11 \"a:\" k2 R",
		"40:14 \"b:\" k2 R",
		"40:9 \", string\" k1",
		"41:11 \"b:\" k2 R",
		"41:5 \"[float64, rune]\" k1",
		"41:6 \"a:\" k2 R",
		"42:10 \" // ignore error\" k0",
		"44:6 \" // ignore error\" k0",
		"45:13 \"a...:\" k2 R",
		"47:15 \"s:\" k2 R",
		"48:11 \"name:\" k2 R",
		"48:15 \" // ignore error\" k0",
		"49:12 \"Inner:\" k2 R E[49:12+Inner:,49:22+Name:,49:27+Tags:]",
		"49:18 \"N:\" k2 R E[49:18+N:]",
		"49:2 \"Outer\" k1 L",
		"49:22 \"Name:\" k2 R E[49:12+Inner:,49:22+Name:,49:27+Tags:]",
		"49:27 \"Tags:\" k2 R E[49:12+Inner:,49:22+Name:,49:27+Tags:]",
		"50:13 \"Inner.\" k2 E[50:13+Inner.]",
		"50:2 \"*Outer\" k1 L",
		"51:16 \"&Outer\" k1",
		"51:29 \"&Outer\" k1",
		"51:3 \"[]*Outer\" k1 L",
		"52:2 \"map[string]Inner\" k1 L",
		"52:28 \"Inner\" k1",
		"52:29 \"N:\" k2 R E[52:29+N:]",
		"58:8 \"map[string]map[string]map[in...\" k1 L",
	}
	if got := hints(map[string]any{"hints": all}); !slices.Equal(got, want) {
		t.Errorf("all kinds:\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
	}
	var def []string
	for _, w := range want {
		if strings.Contains(w, " k2 R") && !strings.Contains(w, " E[") || strings.HasSuffix(w, " k1 L") {
			def = append(def, w) // parameter names and variable types
		}
	}
	if got := hints(map[string]any{}); !slices.Equal(got, def) {
		t.Errorf("no hints setting:\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(def, "\n     "))
	}
	if got := hints(map[string]any{"hints": map[string]bool{}}); len(got) != 0 {
		t.Errorf("an empty hints setting: got %s, want no hints", got)
	}
}
