package goplz

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func hasMsg(ds []map[string]any, sub string) bool {
	for _, d := range ds {
		if m, _ := d["message"].(string); strings.Contains(m, sub) {
			return true
		}
	}
	return false
}

// An unsaved edit that changes a signature reaches the importers: open
// files through the live check, files that are not open through the
// worker. Undoing it clears both.
func TestSignatureChange(t *testing.T) {
	env := testEnv(t)
	aOld := "package a\n\nfunc F() int { return 1 }\n"
	aNew := "package a\n\nfunc F() string { return \"x\" }\n"
	bSrc := "package b\n\nimport \"example.com/m/a\"\n\nvar X = a.F() + 1\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aOld,
		"b/b.go": bSrc,
		"c/c.go": "package c\n\nimport \"example.com/m/a\"\n\nvar Y int = a.F()\n",
	})
	c := startServerWith(t, Config{Env: env, importerAfter: func() time.Duration { return 50 * time.Millisecond }})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile, bFile, cFile := filepath.Join(dir, "a", "a.go"), filepath.Join(dir, "b", "b.go"), filepath.Join(dir, "c", "c.go")
	// The workspace graph (references build it), so importers can be found.
	c.call("workspace/symbol", map[string]any{"query": "F"})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aOld}})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": bSrc}})
	c.waitDiags(bFile, func(ds []map[string]any) bool { return len(ds) == 0 })

	start := time.Now()
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": aNew}}})
	c.waitDiags(bFile, func(ds []map[string]any) bool { return hasMsg(ds, "mismatched types string and untyped int") })
	tb := time.Since(start)
	c.waitDiags(cFile, func(ds []map[string]any) bool { return hasMsg(ds, "cannot use a.F()") })
	tc := time.Since(start)
	t.Logf("open importer in %v, closed importer in %v", tb, tc)
	if tc > 5*time.Second {
		t.Errorf("the closed importer got its diagnostics after %v", tc)
	}

	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 3},
		"contentChanges": []any{map[string]any{"text": aOld}}})
	c.waitDiags(bFile, func(ds []map[string]any) bool { return len(ds) == 0 })
	c.waitDiags(cFile, func(ds []map[string]any) bool { return len(ds) == 0 })
}

// A closed importer gets the type errors of a signature change from the
// daemon, before the worker (here held until the end) answers.
func TestClosedImporterBeforeWorker(t *testing.T) {
	env := testEnv(t)
	aOld := "package a\n\nfunc F() int { return 1 }\n"
	aNew := "package a\n\nfunc F() string { return \"x\" }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aOld,
		"c/c.go": "package c\n\nimport \"example.com/m/a\"\n\nvar Y int = a.F()\n",
	})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	c := startServerWith(t, Config{Env: env, importerAfter: func() time.Duration { return 50 * time.Millisecond }, Worker: func(req CheckRequest) (CheckResult, error) {
		<-release
		return RunCheck(req)
	}})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile, cFile := filepath.Join(dir, "a", "a.go"), filepath.Join(dir, "c", "c.go")
	c.call("workspace/symbol", map[string]any{"query": "F"})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aOld}})
	start := time.Now()
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": aNew}}})
	c.waitDiags(cFile, func(ds []map[string]any) bool { return hasMsg(ds, "cannot use a.F()") })
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("the closed importer got its diagnostics after %v", d)
	}
	once.Do(func() { close(release) })
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 3},
		"contentChanges": []any{map[string]any{"text": aOld}}})
	c.waitDiags(cFile, func(ds []map[string]any) bool { return len(ds) == 0 })
}

// Edits inside function bodies keep the session realm: no export data is
// read again and no go list runs.
func TestBodyEditKeepsRealm(t *testing.T) {
	env := testEnv(t)
	aSrc := func(n int) string { return "package a\n\nfunc F() int { return " + string(rune('0'+n)) + " }\n" }
	bSrc := "package b\n\nimport \"example.com/m/a\"\n\nvar X = a.F() + 1\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aSrc(1),
		"b/b.go": bSrc,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile, bFile := filepath.Join(dir, "a", "a.go"), filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aSrc(1)}})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": bSrc}})
	c.waitDiags(bFile, func(ds []map[string]any) bool { return len(ds) == 0 })
	before := childRealms.Load()
	for v := 2; v <= 6; v++ {
		c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": v},
			"contentChanges": []any{map[string]any{"text": aSrc(v)}}})
		// A hover on b forces a check of b against the session realm.
		c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, bSrc, "F", 0, 0)})
	}
	if n := childRealms.Load() - before; n > 1 {
		t.Errorf("5 body edits made %d realms, want at most 1", n)
	}
}

// Typing in a function body keeps one checked version of the package in
// the shared cache, not one per keystroke.
func TestSharedCheckKeepsLatest(t *testing.T) {
	env := testEnv(t)
	src := func(n int) string { return fmt.Sprintf("package a\n\nfunc F() int { return %d }\n", n) }
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": src(0),
	})
	sh := NewShared()
	c := startServerWith(t, Config{Env: env, Shared: sh})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile := filepath.Join(dir, "a", "a.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": src(0)}})
	for i := 1; i <= 6; i++ {
		c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 1 + i},
			"contentChanges": []any{map[string]any{"text": src(i)}}})
		// A hover checks the current version.
		c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": find(t, src(i), "F", 0, 0)})
	}
	sh.mu.Lock()
	n := 0
	for _, e := range sh.checks {
		if e.c.meta.Path == "example.com/m/a" {
			n++
		}
	}
	sh.mu.Unlock()
	if n > 2 {
		t.Errorf("the shared cache holds %d versions of package a", n)
	}
}

// With an unsaved change of declarations, the definition of the changed
// function from another package is in its file, and the child realm reads
// no export data that the change cannot reach.
func TestChildRealmSharesBase(t *testing.T) {
	env := testEnv(t)
	aOld := "package a\n\nimport \"fmt\"\n\nfunc F() int { fmt.Println(); return 1 }\n"
	aNew := "package a\n\nimport \"fmt\"\n\n// F is new.\nfunc F() string { fmt.Println(); return \"\" }\n"
	bSrc := "package b\n\nimport (\n\t\"fmt\"\n\n\t\"example.com/m/a\"\n)\n\nvar X = a.F()\n\nfunc G() { fmt.Println(X) }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aOld,
		"b/b.go": bSrc,
	})
	sh := NewShared()
	c := startServerWith(t, Config{Env: env, Shared: sh})
	// Export reads of this server only: the realms of other tests may still
	// work in the background.
	exportReads := func() int64 {
		sh.mu.Lock()
		defer sh.mu.Unlock()
		var n int64
		for _, r := range sh.realms {
			n += r.exportReads.Load()
		}
		return n
	}
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile, bFile := filepath.Join(dir, "a", "a.go"), filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aOld}})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": bSrc}})
	at := map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, bSrc, "F", 0, 0)}
	c.call("textDocument/hover", at)
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": aNew}}})
	before := exportReads()
	var locs []location
	_ = json.Unmarshal(c.call("textDocument/definition", at), &locs)
	if len(locs) != 1 || uriPath(locs[0].URI) != aFile || locs[0].Range.Start != find(t, aNew, "F", 1, 0) {
		t.Errorf("definition of a.F after the change: %+v", locs)
	}
	if n := exportReads() - before; n != 0 {
		t.Errorf("the child realm read %d export files that the change does not reach", n)
	}
}

// With more direct importers than the daemon checks itself, the importers
// that name the changed declaration are checked first.
func TestClosedImporterThatNamesTheChange(t *testing.T) {
	env := testEnv(t)
	aOld := "package a\n\nfunc F() int { return 1 }\n\nfunc G() int { return 2 }\n"
	aNew := "package a\n\nfunc F() string { return \"x\" }\n\nfunc G() int { return 2 }\n"
	tree := map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aOld,
		"z/z.go": "package z\n\nimport \"example.com/m/a\"\n\nvar Y int = a.F()\n",
	}
	for i := range 2 * quickImporters {
		p := fmt.Sprintf("d%02d", i)
		tree[p+"/"+p+".go"] = "package " + p + "\n\nimport \"example.com/m/a\"\n\nvar Y = a.G()\n"
	}
	dir := writeTree(t, tree)
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	c := startServerWith(t, Config{Env: env, importerAfter: func() time.Duration { return 50 * time.Millisecond }, Worker: func(req CheckRequest) (CheckResult, error) {
		<-release
		return RunCheck(req)
	}})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	aFile, zFile := filepath.Join(dir, "a", "a.go"), filepath.Join(dir, "z", "z.go")
	c.call("workspace/symbol", map[string]any{"query": "F"})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aOld}})
	start := time.Now()
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": aNew}}})
	c.waitDiags(zFile, func(ds []map[string]any) bool { return hasMsg(ds, "cannot use a.F()") })
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("the closed importer got its diagnostics after %v", d)
	}
}
