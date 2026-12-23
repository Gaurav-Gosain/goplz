package goplz

import (
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func noLog(string, ...any) {}

// TestDaemonStalledClient: a client that stops reading ends its own
// session once a write waits past the write timeout, also with work done
// progress on. Another session of the daemon gets its diagnostics while
// the stalled session still runs.
func TestDaemonStalledClient(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const bad = "package a\n\nvar X int = \"s\"\n"
	tree := map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "a/a.go": bad}
	dirA, dirB := writeTree(t, tree), writeTree(t, tree)
	fa, fb := filepath.Join(dirA, "a", "a.go"), filepath.Join(dirB, "a", "a.go")
	shared := NewShared()

	sc, cc := net.Pipe()
	t.Cleanup(func() { _ = cc.Close() })
	served := make(chan error, 1)
	go func() {
		served <- Serve(Config{Env: env, Shared: shared, NoMemoryLimit: true, Log: noLog, writeTimeout: 5 * time.Second}, sc, sc)
	}()
	w, r := &writer{w: cc}, newReader(cc)
	if err := w.write(message{JSONRPC: "2.0", ID: raw(1), Method: "initialize", Params: raw(map[string]any{"rootUri": pathURI(dirA),
		"capabilities": map[string]any{"window": map[string]any{"workDoneProgress": true}}})}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.read(); err != nil {
		t.Fatal(err)
	}
	// From here on the client reads nothing; its writes block when the
	// server stops reading too.
	go func() {
		_ = w.write(message{JSONRPC: "2.0", Method: "initialized", Params: raw(map[string]any{})})
		_ = w.write(message{JSONRPC: "2.0", Method: "textDocument/didOpen", Params: raw(map[string]any{"textDocument": map[string]any{"uri": pathURI(fa), "languageId": "go", "version": 1, "text": bad}})})
		for i := 2; i < 200; i++ {
			if w.write(message{JSONRPC: "2.0", ID: raw(i), Method: "textDocument/hover", Params: raw(map[string]any{"textDocument": map[string]any{"uri": pathURI(fa)}, "position": lspPos{2, 4}})}) != nil {
				return
			}
		}
	}()

	other := startServerWith(t, Config{Env: env, Shared: shared})
	other.call("initialize", map[string]any{"rootUri": pathURI(dirB), "capabilities": map[string]any{}})
	other.notify("initialized", map[string]any{})
	other.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(fb), "languageId": "go", "version": 1, "text": bad}})
	other.waitDiags(fb, func(d []map[string]any) bool { return len(d) > 0 })
	select {
	case err := <-served:
		t.Fatalf("the stalled session ended (%v) before the other session got its diagnostics", err)
	default:
	}

	select {
	case err := <-served:
		if err == nil {
			t.Error("the stalled session ended without an error")
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the session of a client that reads nothing did not end 15 s later\n%s", goroutines())
	}
}

// TestStalledClientCancels: when a write to the client times out while a
// request handler still runs, the session ends at once: the work queued
// behind the handler starts no go command, and Serve returns when the
// handler does.
func TestStalledClientCancels(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package p\n\nfunc F() int { return 1 }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"p/p.go": src,
		"q/q.go": "package q\n\nimport \"strings\"\n\nfunc Q() string { return strings.ToUpper(\"q\") }\n",
	})
	fp, fq := filepath.Join(dir, "p", "p.go"), filepath.Join(dir, "q", "q.go")
	pdir, qdir := filepath.Dir(fp), filepath.Dir(fq)
	gate := make(chan struct{})
	var gateOnce sync.Once
	openGate := func() { gateOnce.Do(func() { close(gate) }) }
	var stalled atomic.Bool
	var late atomic.Int32
	entered := make(chan struct{})
	var enterOnce sync.Once
	hook := func(d string, args []string) {
		if d == qdir && slices.Contains(args, "-deps") {
			enterOnce.Do(func() { close(entered) })
			<-gate // the hover handler waits in the listing of its imports
			return
		}
		if d == pdir && stalled.Load() {
			late.Add(1)
		}
	}
	old := onList.Swap(&hook)
	sc, cc := net.Pipe()
	served := make(chan struct{}) // closed when Serve returns
	go func() {
		defer close(served)
		_ = Serve(Config{Env: env, Shared: NewShared(), NoMemoryLimit: true, Log: noLog, Indexer: noIndexer, Worker: noWorker, writeTimeout: 300 * time.Millisecond}, sc, sc)
	}()
	t.Cleanup(func() {
		openGate()
		_ = cc.Close()
		select {
		case <-served:
		case <-time.After(10 * time.Second):
		}
		onList.Store(old)
	})
	w, r := &writer{w: cc}, newReader(cc)
	_ = w.write(message{JSONRPC: "2.0", ID: raw(1), Method: "initialize", Params: raw(map[string]any{"rootUri": pathURI(dir),
		"capabilities": map[string]any{"window": map[string]any{"workDoneProgress": true}}})})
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
	// From here on the client reads nothing. The hover waits in the
	// listing of q; its progress report comes after a second and its
	// write times out.
	go func() {
		_ = w.write(message{JSONRPC: "2.0", ID: raw(2), Method: "textDocument/hover", Params: raw(map[string]any{"textDocument": map[string]any{"uri": pathURI(fq)}, "position": lspPos{4, 5}})})
		_ = w.write(message{JSONRPC: "2.0", Method: "textDocument/didSave", Params: raw(map[string]any{"textDocument": map[string]any{"uri": pathURI(fp)}})})
	}()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatalf("the hover did not reach the listing of q in 30 s\n%s", goroutines())
	}
	time.Sleep(3 * time.Second) // its progress report, and the write timeout
	stalled.Store(true)
	openGate()
	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatalf("the session did not end 10 s after its handler went on\n%s", goroutines())
	}
	time.Sleep(time.Second)
	if n := late.Load(); n > 0 {
		t.Errorf("after its write timed out, the session ran go list %d times", n)
	}
}
