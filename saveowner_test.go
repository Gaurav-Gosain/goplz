package goplz

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// The manifest that a new graph writes belongs to saves: the wait for saves
// at the end of a session waits for it. Before, a bare goroutine wrote it,
// and its write could land after the test removed the cache directory.
func TestManifestSaveHasOwner(t *testing.T) {
	env := testEnv(t)
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	var started, done atomic.Bool
	beforeManifestSave = func() {
		started.Store(true)
		time.Sleep(300 * time.Millisecond)
		done.Store(true)
	}
	t.Cleanup(func() { beforeManifestSave = nil })
	const src = "package a\n\nfunc F() {}\n"
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "a/a.go": src})
	f := filepath.Join(dir, "a", "a.go")
	// A test of its own: its cleanup ends the session and waits for saves.
	t.Run("session", func(t *testing.T) {
		c := startServer(t, env)
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
		c.call("textDocument/references", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}, "position": lspPos{2, 5},
			"context": map[string]any{"includeDeclaration": true}})
	})
	if !started.Load() {
		t.Fatal("no new graph made a manifest: the test checks nothing")
	}
	if !done.Load() {
		t.Fatal("the session ended while the manifest of its graph was still being made")
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatal(err)
	}
}
