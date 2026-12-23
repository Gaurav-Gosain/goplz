package goplz

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestStoppedSessionFreesRealm: organize imports loads a package in the
// shared realm under its lock, with a go list of its own. The session's
// client stops reading and the session ends. Its go list stops with it,
// the session returns, and another session gets the realm, all before the
// go list would end by itself.
func TestStoppedSessionFreesRealm(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	// A go command that waits while the marker is there, for a list of fmt.
	bin := t.TempDir()
	marker := filepath.Join(bin, "hold")
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncase \"$1 $*\" in list*\" fmt\"*) while [ -e '" + marker + "' ]; do sleep 0.05; done;; esac\nexec '" + realGo + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() { _ = os.Remove(marker) })

	const src = "package p\n\nvar X = 1\n\nvar _ = fmt.Println\n"
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "p/p.go": src})
	fp := filepath.Join(dir, "p", "p.go")
	entered := make(chan struct{})
	var once sync.Once
	hook := func(_ string, args []string, _, refused bool) {
		if !refused && len(args) > 0 && args[0] == "list" && slices.Contains(args, "fmt") {
			once.Do(func() { close(entered) })
		}
	}
	old := onGoCmd.Swap(&hook)
	t.Cleanup(func() { onGoCmd.Store(old) })

	shared := NewShared()
	sc, cc := net.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = Serve(Config{Env: env, Shared: shared, NoMemoryLimit: true, Log: noLog, Indexer: noIndexer, Worker: noWorker, writeTimeout: 5 * time.Second}, sc, sc)
	}()
	t.Cleanup(func() {
		_ = os.Remove(marker)
		_ = cc.Close()
		select {
		case <-served:
		case <-time.After(10 * time.Second):
		}
	})
	w, r := &writer{w: cc}, newReader(cc)
	_ = w.write(message{JSONRPC: "2.0", ID: raw(1), Method: "initialize", Params: raw(map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})})
	if _, err := r.read(); err != nil {
		t.Fatal(err)
	}
	_ = w.write(message{JSONRPC: "2.0", Method: "initialized", Params: raw(map[string]any{})})
	_ = w.write(message{JSONRPC: "2.0", Method: "textDocument/didOpen", Params: raw(map[string]any{"textDocument": map[string]any{"uri": pathURI(fp), "languageId": "go", "version": 1, "text": src}})})
	for { // the first diagnostics of p: the session's first work is done
		m, err := r.read()
		if err != nil {
			t.Fatal(err)
		}
		if m.Method == "textDocument/publishDiagnostics" && strings.Contains(string(m.Params), "p.go") {
			break
		}
	}
	time.Sleep(time.Second) // the worker run of the open ends
	// From here on the client reads nothing. The reply to documentSymbol
	// times out after 5 s; before that, organize imports waits in the go
	// list of fmt.
	td := map[string]any{"uri": pathURI(fp)}
	go func() {
		_ = w.write(message{JSONRPC: "2.0", ID: raw(2), Method: "textDocument/documentSymbol", Params: raw(map[string]any{"textDocument": td})})
		_ = w.write(message{JSONRPC: "2.0", ID: raw(3), Method: "textDocument/codeAction", Params: raw(map[string]any{"textDocument": td, "range": lspRange{},
			"context": map[string]any{"only": []string{"source.organizeImports"}, "diagnostics": []any{}}})})
	}()
	select {
	case <-entered:
	case <-served:
		// The case of the test is a go list that runs when the session ends.
		t.Fatal("the session ended before organize imports started the go list of fmt")
	case <-time.After(30 * time.Second):
		t.Fatalf("organize imports did not reach the go list of fmt in 30 s\n%s", goroutines())
	}
	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatalf("the session did not end 10 s after its write timed out\n%s", goroutines())
	}
	// Another session of the root gets the shared realm.
	b := startServerWith(t, Config{Env: env, Shared: shared, Worker: noWorker, Indexer: noIndexer})
	b.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	b.notify("initialized", map[string]any{})
	got := make(chan string, 1)
	go func() {
		var h struct{ Contents struct{ Value string } }
		_ = json.Unmarshal(b.call("textDocument/hover", map[string]any{"textDocument": td, "position": find(t, src, "X", 0, 0)}), &h)
		got <- h.Contents.Value
	}()
	select {
	case h := <-got:
		if !strings.Contains(h, "X") {
			t.Errorf("hover in the other session: %q", h)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the other session waited 30 s for the shared realm\n%s", goroutines())
	}
}
