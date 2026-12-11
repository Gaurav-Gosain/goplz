package goplz

import (
	"path/filepath"
	"strings"
	"testing"
)

// Each workspace root has a shared realm with its own copy of the imported
// packages. The realms are bounded by the export data they read: the least
// recently used ones go, and a session whose realm went gets a new one and
// still answers correctly.
func TestRealmsBounded(t *testing.T) {
	env := testEnv(t)
	defer func(n int64) { sharedRealmBytes = n }(sharedRealmBytes)
	sharedRealmBytes = 1
	const src = "package a\n\nimport \"strings\"\n\nfunc A() string { return strings.ToUpper(\"a\") }\n"
	tree := func() string {
		return writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "a/a.go": src})
	}
	sh := NewShared()
	hover := func(c *client, dir string) string {
		f := filepath.Join(dir, "a", "a.go")
		return string(c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}, "position": find(t, src, "ToUpper", 0, 0)}))
	}
	var clients []*client
	var dirs []string
	for range 3 {
		dir := tree()
		c := startServerWith(t, Config{Env: env, Shared: sh})
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		f := filepath.Join(dir, "a", "a.go")
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
		if h := hover(c, dir); !strings.Contains(h, "func strings.ToUpper") {
			t.Fatalf("hover: %s", h)
		}
		clients, dirs = append(clients, c), append(dirs, dir)
	}
	sh.mu.Lock()
	n := len(sh.realms)
	sh.mu.Unlock()
	if n != 1 {
		t.Errorf("%d shared realms over a bound of 1 byte, want 1", n)
	}
	// The first session's realm went: it gets a new one.
	if h := hover(clients[0], dirs[0]); !strings.Contains(h, "func strings.ToUpper") {
		t.Errorf("hover after the realm went: %s", h)
	}
	if !sh.dropIdleRealms(0) {
		t.Error("dropIdleRealms(0) dropped nothing")
	}
	if h := hover(clients[1], dirs[1]); !strings.Contains(h, "func strings.ToUpper") {
		t.Errorf("hover after the idle drop: %s", h)
	}
}

// The realms are also bounded by the live heap: over the budget, the least
// recently used ones go until their share covers the excess.
func TestRealmsBoundedByHeap(t *testing.T) {
	env := testEnv(t)
	defer func(n uint64, f func() uint64) { sharedHeapBudget, liveHeap = n, f }(sharedHeapBudget, liveHeap)
	sharedHeapBudget = 1 << 20
	liveHeap = func() uint64 { return 1 << 30 } // far over the budget
	const src = "package a\n\nimport \"strings\"\n\nfunc A() string { return strings.ToUpper(\"a\") }\n"
	sh := NewShared()
	var clients []*client
	var dirs []string
	for range 3 {
		dir := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "a/a.go": src})
		c := startServerWith(t, Config{Env: env, Shared: sh})
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		f := filepath.Join(dir, "a", "a.go")
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
		if h := string(c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}, "position": find(t, src, "ToUpper", 0, 0)})); !strings.Contains(h, "func strings.ToUpper") {
			t.Fatalf("hover: %s", h)
		}
		clients, dirs = append(clients, c), append(dirs, dir)
	}
	sh.mu.Lock()
	n := len(sh.realms)
	sh.mu.Unlock()
	if n != 1 {
		t.Errorf("%d shared realms with the live heap over the budget, want 1", n)
	}
	f := filepath.Join(dirs[0], "a", "a.go")
	if h := string(clients[0].call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}, "position": find(t, src, "ToUpper", 0, 0)})); !strings.Contains(h, "func strings.ToUpper") {
		t.Errorf("hover after the realm went: %s", h)
	}
}
