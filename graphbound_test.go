package goplz

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// A shared daemon keeps the workspace graph of each root it serves, with
// the file hashes of the root's packages. Graphs that no request used for
// graphIdle go, with their content keys and hashes; a later request loads
// the graph again (from the manifest) and still answers.
func TestGraphsDroppedWhenIdle(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const aSrc = "package a\n\nfunc Hello() int { return 1 }\n"
	sh := NewShared()
	si := sh.idx
	refs := func(c *client, dir string) int {
		f := filepath.Join(dir, "a", "a.go")
		var locs []location
		_ = json.Unmarshal(c.call("textDocument/references", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}, "position": lspPos{2, 5}, "context": map[string]any{"includeDeclaration": true}}), &locs)
		return len(locs)
	}
	var clients []*client
	var dirs []string
	for range 3 {
		dir := writeTree(t, map[string]string{
			"go.mod": "module example.com/m\n\ngo 1.22\n",
			"a/a.go": aSrc,
			"b/b.go": "package b\n\nimport \"example.com/m/a\"\n\nvar X = a.Hello()\n",
		})
		c := startServerWith(t, Config{Env: env, Shared: sh})
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		f := filepath.Join(dir, "a", "a.go")
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": aSrc}})
		if n := refs(c, dir); n != 2 {
			t.Fatalf("%d references, want 2", n)
		}
		clients, dirs = append(clients, c), append(dirs, dir)
	}
	saves.Wait()
	count := func() (graphs, keys, hashes int) {
		si.mu.Lock()
		graphs, keys = len(si.graphs), len(si.keys)
		si.mu.Unlock()
		si.hasher.mu.Lock()
		hashes = len(si.hasher.files)
		si.hasher.mu.Unlock()
		return
	}
	if g, _, h := count(); g != 3 || h == 0 {
		t.Fatalf("before the drop: %d graphs, %d file hashes; want 3 graphs and some hashes", g, h)
	}
	if si.dropIdleGraphs(graphIdle) {
		t.Error("dropIdleGraphs dropped graphs that were just used")
	}
	if !si.dropIdleGraphs(0) {
		t.Fatal("dropIdleGraphs(0) dropped nothing")
	}
	if g, k, h := count(); g != 0 || k != 0 || h != 0 {
		t.Errorf("after the drop: %d graphs, %d key sets, %d file hashes; want none", g, k, h)
	}
	// Only the graph of the root in use comes back.
	if n := refs(clients[1], dirs[1]); n != 2 {
		t.Errorf("%d references after the drop, want 2", n)
	}
	if g, _, _ := count(); g != 1 {
		t.Errorf("%d graphs after one request, want 1", g)
	}
}
