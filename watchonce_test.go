package goplz

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestWatchEventsOnce: one change on disk reaches every session of a
// daemon as its own didChangeWatchedFiles. The first event drops the
// shared realm, the others find it done: a shared daemon once rebuilt a
// cold realm for each of its twelve sessions after every edit of another
// agent. Every answer after an event is the new one: also when the
// session that hears first had no realm, after a file is deleted, made
// again and deleted again, after a build tag drops a file (of the package
// and a sibling of the open file), after a file goes back to the content
// of an earlier event while a realm read the content between, and when
// the events of a file made again and deleted again come late. The
// event leaves the workspace graph of another root alone.
func TestWatchEventsOnce(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const bSrc = "package b\n\nimport \"example.com/m/a\"\n\nvar V = a.F()\n\nvar W = a.G()\n\nvar Y = Z\n"
	const cSrc = "package b\n\nvar Z = 1\n"
	const gSrc = "package a\n\nfunc G() int { return 2 }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": "package a\n\nfunc F() int { return 1 }\n",
		"a/g.go": gSrc,
		"b/b.go": bSrc,
		"b/c.go": cSrc,
	})
	other := writeTree(t, map[string]string{
		"go.mod": "module example.com/o\n\ngo 1.22\n",
		"o/o.go": "package o\n\nfunc G() int { return 2 }\n",
	})
	shared := NewShared()
	bFile := filepath.Join(dir, "b", "b.go")
	aFile := filepath.Join(dir, "a", "a.go")
	gFile := filepath.Join(dir, "a", "g.go")
	cFile := filepath.Join(dir, "b", "c.go")
	session := func(open bool) *client {
		c := startServerWith(t, Config{Env: env, Shared: shared})
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		c.notify("initialized", map[string]any{})
		if open {
			c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": bSrc}})
		}
		return c
	}
	var cs []*client
	for range 4 {
		cs = append(cs, session(true))
	}
	hover := func(c *client, name string) string {
		var h struct{ Contents struct{ Value string } }
		_ = json.Unmarshal(c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, bSrc, name, 0, 0)}), &h)
		return h.Contents.Value
	}
	event := func(c *client, path string, typ int) {
		c.notify("workspace/didChangeWatchedFiles", map[string]any{"changes": []any{map[string]any{"uri": pathURI(path), "type": typ}}})
	}
	write := func(path, text string) {
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := func(what, got, sub string) {
		t.Helper()
		if !strings.Contains(got, sub) {
			t.Errorf("%s: hover %q, want %q in it", what, got, sub)
		}
	}
	realmOf := func() *realm {
		shared.mu.Lock()
		defer shared.mu.Unlock()
		for k, r := range shared.realms {
			if strings.HasSuffix(k, "\x00"+dir) {
				return r
			}
		}
		return nil
	}
	oc := startServerWith(t, Config{Env: env, Shared: shared})
	oc.call("initialize", map[string]any{"rootUri": pathURI(other), "capabilities": map[string]any{}})
	oFile := filepath.Join(other, "o", "o.go")
	oc.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(oFile), "languageId": "go", "version": 1, "text": "package o\n\nfunc G() int { return 2 }\n"}})
	oc.call("textDocument/references", map[string]any{"textDocument": map[string]any{"uri": pathURI(oFile)}, "position": lspPos{2, 5}, "context": map[string]any{"includeDeclaration": true}})
	for _, c := range cs {
		want("before the change", hover(c, "F"), "func a.F() int")
	}

	// 1. Each session uses the shared realm of the moment, then gets the
	// event: one new realm in all, and every answer is the new one.
	write(aFile, "package a\n\nfunc F() string { return \"\" }\n")
	seen := map[*realm]bool{}
	for i, c := range cs {
		hover(c, "F")
		event(c, aFile, 2)
		want("session "+strconv.Itoa(i)+" after its event", hover(c, "F"), "func a.F() string")
		seen[realmOf()] = true
	}
	// Without a change time (systems other than Linux and macOS) every
	// event acts.
	if hasCtime := runtime.GOOS == "linux" || runtime.GOOS == "darwin"; hasCtime && len(seen) != 1 {
		t.Errorf("%d shared realms made for one change heard by %d sessions, want 1", len(seen), len(cs))
	}

	// 2. A session without a realm hears first; the others answer anew.
	quiet := session(false)
	write(aFile, "package a\n\nfunc F() bool { return true }\n")
	event(quiet, aFile, 2)
	// A request of the same session: its answer comes after the event.
	quiet.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, bSrc, "F", 0, 0)})
	want("after an event in a session without a realm", hover(cs[0], "F"), "func a.F() bool")

	// 3. Deleted, made again, deleted again.
	c := cs[1]
	if err := os.Remove(gFile); err != nil {
		t.Fatal(err)
	}
	event(c, gFile, 3)
	if h := hover(c, "G"); strings.Contains(h, "func a.G") {
		t.Errorf("after the delete: hover %q, want no G", h)
	}
	write(gFile, gSrc)
	event(c, gFile, 1)
	want("after the file came back", hover(c, "G"), "func a.G() int")
	if err := os.Remove(gFile); err != nil {
		t.Fatal(err)
	}
	event(c, gFile, 3)
	if h := hover(c, "G"); strings.Contains(h, "func a.G") {
		t.Errorf("after the second delete: hover %q, want no G", h)
	}

	// 4. A build tag drops the file, and taking it out brings it back.
	write(gFile, "//go:build ignore\n\n"+gSrc)
	event(c, gFile, 1)
	if h := hover(c, "G"); strings.Contains(h, "func a.G") {
		t.Errorf("with the build tag: hover %q, want no G", h)
	}
	write(gFile, gSrc)
	event(c, gFile, 2)
	want("without the build tag", hover(c, "G"), "func a.G() int")
	// A sibling of the open file, in the package listing of the session.
	write(cFile, "//go:build ignore\n\n"+cSrc)
	event(c, cFile, 2)
	if h := hover(c, "Z"); strings.Contains(h, "var Z") {
		t.Errorf("with the build tag on a sibling: hover %q, want no Z", h)
	}
	write(cFile, cSrc)
	event(c, cFile, 2)
	want("without the build tag on the sibling", hover(c, "Z"), "var Z int")

	// 5. The content goes back to that of an earlier event while a realm
	// read the content between: that realm goes too.
	write(aFile, "package a\n\nfunc F() int8 { return 0 }\n")
	event(c, bFile, 2) // another file's event: a realm of now
	want("with the content between", hover(c, "F"), "func a.F() int8")
	time.Sleep(10 * time.Millisecond) // a change time after the realm
	write(aFile, "package a\n\nfunc F() bool { return true }\n")
	event(c, aFile, 2)
	want("back at the content of an earlier event", hover(c, "F"), "func a.F() bool")

	// 6. Deleted, made again and deleted again, and the events of the last
	// two come late: both read the file gone. A realm made after the first
	// delete read the file between, so the late events drop that realm.
	if err := os.Remove(gFile); err != nil {
		t.Fatal(err)
	}
	event(c, gFile, 3)
	write(gFile, gSrc)
	want("made again, before its event", hover(c, "G"), "func a.G() int")
	if err := os.Remove(gFile); err != nil {
		t.Fatal(err)
	}
	event(c, gFile, 1)
	event(c, gFile, 3)
	if h := hover(c, "G"); strings.Contains(h, "func a.G") {
		t.Errorf("after the late events of a second delete: hover %q, want no G", h)
	}

	si := shared.idx
	si.mu.Lock()
	defer si.mu.Unlock()
	found := false
	for k, e := range si.graphs {
		if root, _, _ := strings.Cut(k, "\x00"); root == other {
			found = true
			if e.stale {
				t.Errorf("a change in %s made the graph of %s stale", dir, other)
			}
		}
	}
	if !found {
		t.Errorf("no workspace graph of %s", other)
	}
}

// TestWatchGraphOnce: two editor roots of one module share its workspace
// graph but have their own realms. A change on disk comes back to the
// content of an earlier event after the graph read the content between;
// the late events of the change find the realm of the first root stale
// and act on no realm. They still make the graph stale: it read the file
// before the last change.
func TestWatchGraphOnce(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const bSrc = "package b\n\nvar Y = Z\n"
	const cSrc = "package b\n\nvar Z = 1\n"
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "b/b.go": bSrc, "b/c.go": cSrc})
	bFile, cFile := filepath.Join(dir, "b", "b.go"), filepath.Join(dir, "b", "c.go")
	shared := NewShared()
	session := func(root string) *client {
		c := startServerWith(t, Config{Env: env, Shared: shared, Worker: noWorker, Indexer: noIndexer})
		c.call("initialize", map[string]any{"rootUri": pathURI(root), "capabilities": map[string]any{}})
		c.notify("initialized", map[string]any{})
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": bSrc}})
		return c
	}
	a, b := session(dir), session(filepath.Join(dir, "b"))
	hover := func(c *client) string {
		var h struct{ Contents struct{ Value string } }
		_ = json.Unmarshal(c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, bSrc, "Z", 0, 0)}), &h)
		return h.Contents.Value
	}
	event := func(c *client) {
		c.notify("workspace/didChangeWatchedFiles", map[string]any{"changes": []any{map[string]any{"uri": pathURI(cFile), "type": 2}}})
	}
	write := func(text string) {
		time.Sleep(20 * time.Millisecond) // a change time after what came before
		if err := os.WriteFile(cFile, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if h := hover(a); !strings.Contains(h, "var Z int") {
		t.Fatalf("before the changes: hover %q", h)
	}
	// 1. A build tag drops c.go; root a hears it.
	write("//go:build ignore\n\n" + cSrc)
	event(a)
	// 2. The tag goes; the event comes late. Root b loads the graph of the
	// module, with c.go in it.
	write(cSrc)
	b.call("textDocument/references", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, bSrc, "Z", 0, 0), "context": map[string]any{"includeDeclaration": true}})
	// 3. The tag comes back. The late events of 2 and 3 reach root a.
	write("//go:build ignore\n\n" + cSrc)
	event(a)
	event(a)
	if h := hover(a); strings.Contains(h, "var Z") {
		t.Errorf("with the build tag back: hover %q, want no Z", h)
	}
}

// TestWatchSymlinkGraph: b/c.go is a link to one of two files outside the
// package; one has a build tag that drops it. Late events of a change of
// the link find the target with the state and change time of an earlier
// event, while a graph of the other root read the other target. An event
// for a link acts each time: the target's stamp tells nothing of the link.
func TestWatchSymlinkGraph(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const bSrc = "package b\n\nvar Y = Z\n"
	const cSrc = "package b\n\nvar Z = 1\n"
	dir := writeTree(t, map[string]string{
		"go.mod":        "module example.com/m\n\ngo 1.22\n",
		"b/b.go":        bSrc,
		"ext/plain.txt": cSrc,
		"ext/tag.txt":   "//go:build ignore\n\n" + cSrc,
	})
	bFile, cFile := filepath.Join(dir, "b", "b.go"), filepath.Join(dir, "b", "c.go")
	link := func(target string) {
		time.Sleep(20 * time.Millisecond)
		_ = os.Remove(cFile)
		if err := os.Symlink(filepath.Join(dir, "ext", target), cFile); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	link("plain.txt")
	shared := NewShared()
	session := func(root string) *client {
		c := startServerWith(t, Config{Env: env, Shared: shared, Worker: noWorker, Indexer: noIndexer})
		c.call("initialize", map[string]any{"rootUri": pathURI(root), "capabilities": map[string]any{}})
		c.notify("initialized", map[string]any{})
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": bSrc}})
		return c
	}
	a, b := session(dir), session(filepath.Join(dir, "b"))
	hover := func(c *client) string {
		var h struct{ Contents struct{ Value string } }
		_ = json.Unmarshal(c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, bSrc, "Z", 0, 0)}), &h)
		return h.Contents.Value
	}
	event := func(c *client) {
		c.notify("workspace/didChangeWatchedFiles", map[string]any{"changes": []any{map[string]any{"uri": pathURI(cFile), "type": 2}}})
		// A request after the event: the session has handled the event.
		c.call("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}})
	}
	if h := hover(a); !strings.Contains(h, "var Z int") {
		t.Fatalf("before the changes: hover %q", h)
	}
	// 1. The link goes to the tagged file; root a hears it.
	link("tag.txt")
	event(a)
	// 2. The link goes back; the event comes late. Root b loads the graph
	// of the module, with c.go in it.
	link("plain.txt")
	b.call("textDocument/references", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": find(t, bSrc, "Z", 0, 0), "context": map[string]any{"includeDeclaration": true}})
	// 3. The link goes to the tagged file again. The late events of 2 and
	// 3 reach root a.
	link("tag.txt")
	event(a)
	event(a)
	if h := hover(a); strings.Contains(h, "var Z") {
		t.Errorf("with the link at the tagged file: hover %q, want no Z", h)
	}
}
