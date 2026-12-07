package goplz

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A new daemon on a workspace with a manifest answers its first definition
// without go list: the graph, the package of the file and the export
// listing come from the manifest.
func TestRestartWithoutGoList(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	bSrc := "package b\n\nimport \"example.com/m/a\"\n\nvar X = a.F()\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": "package a\n\nfunc F() int { return 1 }\n",
		"b/b.go": bSrc,
	})
	bFile := filepath.Join(dir, "b", "b.go")
	session := func(sh *Shared) *client {
		c := startServerWith(t, Config{Env: env, Shared: sh})
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": bSrc}})
		return c
	}
	def := func(c *client) []location {
		var locs []location
		_ = json.Unmarshal(c.call("textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, bSrc, "F", 0, 0)}), &locs)
		return locs
	}
	first := session(NewShared())
	first.call("textDocument/references", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, bSrc, "F", 0, 0), "context": map[string]any{"includeDeclaration": true}})
	if len(def(first)) != 1 {
		t.Fatal("no definition in the first daemon")
	}
	// The manifest is written in the background: wait for its listing.
	ek := envKey(env)
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		if m := loadManifest(realDir(dir), ek); m != nil && len(m.Exports) > 0 {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("no manifest with an export listing")
		}
	}

	before := goLists.Load()
	second := session(NewShared())
	locs := def(second)
	if len(locs) != 1 || uriPath(locs[0].URI) != filepath.Join(dir, "a", "a.go") {
		t.Errorf("definition after the restart: %+v", locs)
	}
	if n := goLists.Load() - before; n != 0 {
		t.Errorf("the restarted daemon ran go list %d times before its first answer", n)
	}

	// F changes on disk while no daemon runs: the saved listing of a no
	// longer holds, and the next daemon must not use it.
	aFile := filepath.Join(dir, "a", "a.go")
	if err := os.WriteFile(aFile, []byte("package a\n\nfunc F() string { return \"\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(aFile, later, later)
	third := session(NewShared())
	var h struct{ Contents struct{ Value string } }
	_ = json.Unmarshal(third.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, bSrc, "F", 0, 0)}), &h)
	if !strings.Contains(h.Contents.Value, "func a.F() string") {
		t.Errorf("hover after F changed on disk: %q", h.Contents.Value)
	}
}
