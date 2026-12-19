package goplz

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// A dependency without export data (it has a type error, so neither go list
// nor the export cache gives any) does not reach the unsaved files because
// of that: the child realm takes it, and the packages that import it, from
// the base realm. Before, the child checked it from source again and read
// the export data of its importers again on every keystroke.
// realmCounters sums the counters of the shared realms of sh: the work
// that other tests leave running does not count.
func realmCounters(sh *Shared) (exportReads, sourceChecks, serialSourceChecks int64) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	for _, r := range sh.realms {
		exportReads += r.exportReads.Load()
		sourceChecks += r.sourceChecks.Load()
		serialSourceChecks += r.serialSourceChecks.Load()
	}
	return
}

func TestChildRealmSharesDepWithoutExport(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	aOld := "package a\n\nfunc F() int { return 1 }\n"
	aNew := "package a\n\n// F is new.\nfunc F() string { return \"\" }\n"
	bSrc := "package b\n\nimport (\n\t\"example.com/m/a\"\n\t\"example.com/m/d\"\n\t\"example.com/m/e\"\n)\n\nvar X = a.F()\n\nvar Y = d.D\n\nvar Z = e.E\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aOld,
		"b/b.go": bSrc,
		"d/d.go": "package d\n\nimport \"example.com/m/e\"\n\nvar D = e.E\n",
		"e/e.go": "package e\n\nvar E int = 1\n\nvar Bad int = \"not an int\"\n",
	})
	sh := NewShared()
	c := startServerWith(t, Config{Env: env, Shared: sh})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile, bFile := filepath.Join(dir, "a", "a.go"), filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aOld}})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": bSrc}})
	at := map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, bSrc, "D", 0, 0)}
	c.call("textDocument/hover", at)
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": aNew}}})
	reads, checks, _ := realmCounters(sh)
	var locs []location
	_ = json.Unmarshal(c.call("textDocument/definition", at), &locs)
	if len(locs) != 1 || uriPath(locs[0].URI) != filepath.Join(dir, "d", "d.go") {
		t.Errorf("definition of d.D after the change: %+v", locs)
	}
	reads1, checks1, _ := realmCounters(sh)
	if n := reads1 - reads; n != 0 {
		t.Errorf("the child realm read %d export files that the change does not reach", n)
	}
	// From source: the changed package a only. The base realm checked e
	// before the change.
	if n := checks1 - checks; n != 1 {
		t.Errorf("%d packages checked from source after the change, want 1 (the changed package)", n)
	}
}
