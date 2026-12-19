package goplz

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

const pSrc = `package b

import "example.com/m/a"

func G(n int, rest ...string) *a.T { return nil }

func F() {
	x := 1
	x++
	t := G(x, "s", "u")
	_ = t
}
`

func TestPassive(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": "package a\n\n// T is a type.\ntype T struct{ N int }\n",
		"b/b.go": pSrc,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	bFile := filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": pSrc}})
	at := func(needle string, n, off int) map[string]any {
		return map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, pSrc, needle, n, off)}
	}

	// Type definition of t (a *a.T) is a.T.
	var locs []location
	_ = json.Unmarshal(c.call("textDocument/typeDefinition", at("t :=", 0, 0)), &locs)
	if len(locs) != 1 || uriPath(locs[0].URI) != filepath.Join(dir, "a", "a.go") || locs[0].Range.Start != (lspPos{3, 5}) {
		t.Errorf("type definition of t: %+v", locs)
	}

	// Highlights of x: its definition (write), x++ (write), the read in G(x, ...).
	var hs []highlight
	_ = json.Unmarshal(c.call("textDocument/documentHighlight", at("x :=", 0, 0)), &hs)
	kinds := map[int]int{}
	for _, h := range hs {
		kinds[h.Kind]++
	}
	if len(hs) != 3 || kinds[3] != 2 || kinds[2] != 1 {
		t.Errorf("highlights of x: %+v", hs)
	}

	// Signature help inside G(x, "s", |"u"): the variadic parameter is active.
	var sh struct {
		Signatures []struct {
			Label      string
			Parameters []paramInfo
		}
		ActiveParameter int
	}
	_ = json.Unmarshal(c.call("textDocument/signatureHelp", at("\"u\"", 0, 0)), &sh)
	if len(sh.Signatures) != 1 || sh.Signatures[0].Label != "G(n int, rest ...string) *a.T" || sh.ActiveParameter != 1 {
		t.Errorf("signature help: %+v", sh)
	} else if p := sh.Signatures[0].Parameters[1].Label; sh.Signatures[0].Label[p[0]:p[1]] != "rest ...string" {
		t.Errorf("parameter label %v", p)
	}

	// Signature help with the cursor on the callee name, as gopls gives it.
	sh.Signatures = nil
	_ = json.Unmarshal(c.call("textDocument/signatureHelp", at("G(x", 0, 0)), &sh)
	if len(sh.Signatures) != 1 || sh.Signatures[0].Label != "G(n int, rest ...string) *a.T" {
		t.Errorf("signature help on the callee name: %+v", sh)
	}
}
