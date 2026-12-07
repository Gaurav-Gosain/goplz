package golsp

import (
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
	c := startServer(t, env)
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
	c := startServerWith(t, Config{Env: env, Worker: func(req CheckRequest) (CheckResult, error) {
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
