package goplz

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUnimportedCompletion(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package b\n\nimport \"example.com/m/a\"\n\nvar _ = a.Hello\n\nfunc F() {\n\tstrings.ToU\n}\n"
	dir := writeTree(t, map[string]string{
		"go.mod":    "module example.com/m\n\ngo 1.22\n",
		"a/a.go":    "package a\n\nimport \"strings\"\n\nfunc Hello() string { return strings.ToUpper(\"hi\") }\n",
		"util/u.go": "package util\n\nfunc Help() {}\n",
		"b/b.go":    src,
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	bFile := filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": src}})
	complete := func(at lspPos) []compItem {
		var cl struct{ Items []compItem }
		_ = json.Unmarshal(c.call("textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": at}), &cl)
		return cl.Items
	}
	const wantImports = "import (\n\t\"strings\"\n\n\t\"example.com/m/a\"\n)\n"

	// Members of a package the file does not import, with the import.
	items := complete(find(t, src, "strings.ToU", 0, 11))
	if len(items) == 0 || items[0].Label != "ToUpper" {
		t.Fatalf("strings.ToU: %+v", items)
	}
	if got := apply(t, src, items[0].AdditionalTextEdits); !strings.Contains(got, wantImports) || !strings.Contains(got, "\tstrings.ToU\n") {
		t.Errorf("strings.ToU edit:\n%s", got)
	}

	// Package names: the standard library and the workspace.
	src2 := strings.Replace(src, "\tstrings.ToU\n", "\tstrin\n\tuti\n", 1)
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "version": 2}, "contentChanges": []any{map[string]any{"text": src2}}})
	items = complete(find(t, src2, "strin\n", 0, 5))
	var it *compItem
	for i := range items {
		if items[i].Label == "strings" {
			it = &items[i]
			break
		}
	}
	if it == nil || it.Kind != ckModule || it.Detail != "\"strings\"" {
		t.Fatalf("strin: %+v", items)
	}
	if got := apply(t, src2, it.AdditionalTextEdits); !strings.Contains(got, wantImports) {
		t.Errorf("strin edit:\n%s", got)
	}
	// Workspace packages come from the graph once it is in memory:
	// completion does not wait for go list.
	found := false
	for i := 0; i < 100 && !found; i++ {
		items = complete(find(t, src2, "uti\n", 0, 3))
		for _, it := range items {
			if it.Label == "util" && it.Detail == "\"example.com/m/util\"" {
				found = true
			}
			if it.Label == "a" {
				t.Errorf("uti: offers the imported package a")
			}
		}
		if !found {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !found {
		t.Fatalf("uti: %+v", items)
	}

	// Accept the completion of strings: the import edit runs no go list on
	// the next completion.
	src3 := apply(t, src2, append([]textEdit{{Range: it.TextEdit.Range, NewText: it.TextEdit.NewText}}, it.AdditionalTextEdits...))
	before := goLists.Load()
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "version": 3}, "contentChanges": []any{map[string]any{"text": src3}}})
	items = complete(find(t, src3, "uti\n", 0, 3))
	if n := goLists.Load() - before; n != 0 {
		t.Errorf("completion after an import edit ran go list %d times", n)
	}
	if len(items) == 0 {
		t.Errorf("uti after the import edit: no items")
	}

	// A stale graph: completion answers without the go list of the
	// workspace, which runs in the background (held here until the end).
	release := make(chan struct{})
	hook := func(d string, _ []string) {
		if realDir(d) == realDir(dir) {
			<-release
		}
	}
	onList.Store(&hook)
	t.Cleanup(func() {
		onList.Store(nil)
		close(release)
	})
	// A new file on disk: the manifest of the graph no longer holds.
	if err := os.WriteFile(filepath.Join(dir, "util", "u2.go"), []byte("package util\n\nfunc Two() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.notify("workspace/didChangeWatchedFiles", map[string]any{"changes": []any{map[string]any{"uri": pathURI(filepath.Join(dir, "util", "u2.go")), "type": 1}}})
	done := make(chan []compItem, 1)
	go func() { done <- complete(find(t, src3, "uti\n", 0, 3)) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("completion with a stale graph waits for the go list of the workspace")
	}
}
