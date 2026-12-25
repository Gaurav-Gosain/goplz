package goplz

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// client drives a server in process.
type client struct {
	t     *testing.T
	w     *writer
	mu    sync.Mutex
	id    int
	resp  map[string]chan *message
	diags map[string][]map[string]any
	dch   chan struct{}
	gone  chan struct{} // closed when the server ends the session
	// progress holds the work done progress the server sent: "create" and
	// the kinds of $/progress values.
	progress []string
	// shown holds the window/showMessage texts the server sent.
	shown []string
	// history holds every diagnostics publication by file, oldest first.
	history map[string][][]map[string]any
}

func startServer(t *testing.T, env []string) *client {
	t.Helper()
	return startServerWith(t, Config{Env: env})
}

// startServerWith starts a server with cfg; sessions given the same Shared
// share realms, checks and the index, as in a daemon.
func startServerWith(t *testing.T, cfg Config) *client {
	t.Helper()
	if !strings.HasPrefix(os.Getenv("XDG_CACHE_HOME"), os.TempDir()) {
		// Segments and manifests go to the test's own cache.
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
	}
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	c := &client{t: t, w: &writer{w: cw}, resp: map[string]chan *message{}, diags: map[string][]map[string]any{}, dch: make(chan struct{}, 100), gone: make(chan struct{})}
	var done atomic.Bool
	origLog := cfg.Log
	logf := func(f string, a ...any) {
		if origLog != nil {
			origLog(f, a...)
		}
		if !done.Load() {
			t.Logf(f, a...)
		}
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		cfg.NoMemoryLimit, cfg.Log = true, logf
		_ = Serve(cfg, sr, sw)
		_ = sw.Close()
	}()
	go c.readLoop(cr)
	t.Cleanup(func() {
		done.Store(true)
		_ = c.w.write(message{JSONRPC: "2.0", Method: "exit"})
		_ = cw.Close()
		// The session and its manifest writes end before the test's cache
		// directory goes away.
		select {
		case <-served:
		case <-time.After(10 * time.Second):
			t.Errorf("the session did not end 10 s after exit\n%s", goroutines())
		}
		saves.Wait()
	})
	return c
}

func (c *client) readLoop(cr io.Reader) {
	defer close(c.gone)
	{
		r := newReader(cr)
		for {
			m, err := r.read()
			if err != nil {
				return
			}
			if m.Method == "window/workDoneProgress/create" || m.Method == "$/progress" {
				var p struct{ Value struct{ Kind string } }
				_ = json.Unmarshal(m.Params, &p)
				kind := p.Value.Kind
				if m.Method != "$/progress" {
					kind = "create"
				}
				c.mu.Lock()
				c.progress = append(c.progress, kind)
				c.mu.Unlock()
				continue
			}
			if m.Method == "window/showMessage" || m.Method == "window/logMessage" {
				var p struct{ Message string }
				_ = json.Unmarshal(m.Params, &p)
				if m.Method == "window/showMessage" {
					c.mu.Lock()
					c.shown = append(c.shown, p.Message)
					c.mu.Unlock()
				}
				continue
			}
			if m.Method == "textDocument/publishDiagnostics" {
				var p struct {
					URI         string
					Diagnostics []map[string]any
				}
				_ = json.Unmarshal(m.Params, &p)
				c.mu.Lock()
				c.diags[uriPath(p.URI)] = p.Diagnostics
				if c.history == nil {
					c.history = map[string][][]map[string]any{}
				}
				c.history[uriPath(p.URI)] = append(c.history[uriPath(p.URI)], p.Diagnostics)
				c.mu.Unlock()
				// A wake-up for waitDiags; a full buffer already holds one, and
				// a test that never waits must not stall the reader.
				select {
				case c.dch <- struct{}{}:
				default:
				}
				continue
			}
			c.mu.Lock()
			ch := c.resp[string(m.ID)]
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
	}
}

func (c *client) call(method string, params any) json.RawMessage {
	c.t.Helper()
	c.mu.Lock()
	c.id++
	id := raw(c.id)
	ch := make(chan *message, 1)
	c.resp[string(id)] = ch
	c.mu.Unlock()
	if err := c.w.write(message{JSONRPC: "2.0", ID: id, Method: method, Params: raw(params)}); err != nil {
		c.t.Fatal(err)
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			c.t.Fatalf("%s: %s", method, m.Error.Message)
		}
		return m.Result
	case <-time.After(2 * time.Minute):
		c.t.Fatalf("%s: no response\n%s", method, goroutines())
	}
	return nil
}

// callErr makes a request and returns its error message ("" for success).
func (c *client) callErr(method string, params any) string {
	c.t.Helper()
	c.mu.Lock()
	c.id++
	id := raw(c.id)
	ch := make(chan *message, 1)
	c.resp[string(id)] = ch
	c.mu.Unlock()
	_ = c.w.write(message{JSONRPC: "2.0", ID: id, Method: method, Params: raw(params)})
	select {
	case m := <-ch:
		if m.Error != nil {
			return m.Error.Message
		}
		return ""
	case <-time.After(2 * time.Minute):
		c.t.Fatalf("%s: no response\n%s", method, goroutines())
	}
	return ""
}

func (c *client) notify(method string, params any) {
	_ = c.w.write(message{JSONRPC: "2.0", Method: method, Params: raw(params)})
}

// waitDiags waits until file has diagnostics that satisfy ok.
func (c *client) waitDiags(file string, ok func([]map[string]any) bool) []map[string]any {
	c.t.Helper()
	// Under the 30 s of a local probe, so a failure prints what arrived.
	deadline := time.After(12 * time.Second)
	for {
		c.mu.Lock()
		d, seen := c.diags[file]
		c.mu.Unlock()
		if seen && ok(d) {
			return d
		}
		select {
		case <-c.dch:
		case <-deadline:
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			c.t.Logf("goroutines:\n%s", buf[:n])
			c.t.Fatalf("diagnostics of %s: got %v", file, d)
		}
	}
}

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func testEnv(t *testing.T) []string {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command")
	}
	return append(os.Environ(), "GOFLAGS=", "GOWORK=off", "GOPROXY=off")
}

const bSrc = `package b

import (
	"fmt"

	"example.com/m/a"
)

func F() {
	fmt.Println(a.Hello())
	var t a.T
	_ = t.N
	var x int = "s"
}
`

func TestDiagnosticsDefinitionHover(t *testing.T) {
	env := testEnv(t)
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": "package a\n\n// Hello says hello.\nfunc Hello() string { return \"hi\" }\n\n// T is a type.\ntype T struct {\n\t// N is a number.\n\tN int\n}\n",
		"b/b.go": bSrc,
		"b/c.go": "package b\n\nfunc G() int { return undefinedName }\n",
	})
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	bFile := filepath.Join(dir, "b", "b.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": bSrc}})

	// Live diagnostics of the open file.
	has := func(sub string) func([]map[string]any) bool {
		return func(ds []map[string]any) bool {
			for _, d := range ds {
				if strings.Contains(d["message"].(string), sub) {
					return true
				}
			}
			return false
		}
	}
	c.waitDiags(bFile, has("cannot use \"s\""))
	// The worker's diagnostics of a file that is not open.
	cd := c.waitDiags(filepath.Join(dir, "b", "c.go"), has("undefined: undefinedName"))
	r := cd[0]["range"].(map[string]any)["start"].(map[string]any)
	if r["line"].(float64) != 2 || r["character"].(float64) != 22 {
		t.Errorf("c.go diagnostic at %v, want 2:22", r)
	}

	pos := func(line, col int) map[string]any {
		return map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile)}, "position": map[string]any{"line": line, "character": col}}
	}
	var locs []location
	// a.Hello -> a/a.go:3:5 (0-based 3:5).
	_ = json.Unmarshal(c.call("textDocument/definition", pos(9, 17)), &locs)
	if len(locs) != 1 || uriPath(locs[0].URI) != filepath.Join(dir, "a", "a.go") || locs[0].Range.Start != (lspPos{3, 5}) || locs[0].Range.End != (lspPos{3, 10}) {
		t.Errorf("definition of a.Hello: %+v", locs)
	}
	// fmt.Println -> GOROOT/src/fmt/print.go.
	locs = nil
	_ = json.Unmarshal(c.call("textDocument/definition", pos(9, 7)), &locs)
	if len(locs) != 1 || !strings.HasSuffix(uriPath(locs[0].URI), filepath.Join("src", "fmt", "print.go")) {
		t.Errorf("definition of fmt.Println: %+v", locs)
	}
	// Field N of an imported type.
	locs = nil
	_ = json.Unmarshal(c.call("textDocument/definition", pos(11, 7)), &locs)
	if len(locs) != 1 || locs[0].Range.Start != (lspPos{8, 1}) {
		t.Errorf("definition of t.N: %+v", locs)
	}

	var h struct {
		Contents struct{ Value string }
		Range    lspRange
	}
	_ = json.Unmarshal(c.call("textDocument/hover", pos(9, 17)), &h)
	if !strings.Contains(h.Contents.Value, "func a.Hello() string") || !strings.Contains(h.Contents.Value, "Hello says hello.") {
		t.Errorf("hover of a.Hello: %q", h.Contents.Value)
	}
	if h.Range.Start != (lspPos{9, 15}) || h.Range.End != (lspPos{9, 20}) {
		t.Errorf("hover range: %+v", h.Range)
	}
	_ = json.Unmarshal(c.call("textDocument/hover", pos(11, 7)), &h)
	if !strings.Contains(h.Contents.Value, "field N int") || !strings.Contains(h.Contents.Value, "N is a number.") {
		t.Errorf("hover of t.N: %q", h.Contents.Value)
	}
	// A type: its declaration from source, with the comments inside it.
	_ = json.Unmarshal(c.call("textDocument/hover", pos(10, 9)), &h)
	if !strings.Contains(h.Contents.Value, "type T struct {") || !strings.Contains(h.Contents.Value, "// N is a number.") {
		t.Errorf("hover of a.T: %q", h.Contents.Value)
	}
	_ = json.Unmarshal(c.call("textDocument/hover", pos(9, 7)), &h)
	if !strings.Contains(h.Contents.Value, "func fmt.Println(a ...any) (n int, err error)") || !strings.Contains(h.Contents.Value, "Println formats") {
		t.Errorf("hover of fmt.Println: %q", h.Contents.Value)
	}

	// An edit that fixes the error clears it.
	fixed := strings.Replace(bSrc, `var x int = "s"`, "var x int = 1\n\t_ = x", 1)
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "version": 2}, "contentChanges": []any{map[string]any{"text": fixed}}})
	c.waitDiags(bFile, func(ds []map[string]any) bool { return len(ds) == 0 })
}

// ListRetry: a go list whose output names a package the module does not
// require runs once more with the flag the hook returns (here a -modfile that
// requires and replaces the missing module). A module that needs nothing lists once.
func TestListRetry(t *testing.T) {
	env := testEnv(t)
	extra := writeTree(t, map[string]string{
		"go.mod":   "module example.com/extra\n\ngo 1.24\n",
		"extra.go": "package extra\n\nconst N = 1\n",
	})
	ListRetry = func(dir string, env []string, text string) string {
		if !strings.Contains(text, "example.com/extra") {
			return ""
		}
		alt := filepath.Join(t.TempDir(), "go.mod")
		mod := "module example.com/uses\n\ngo 1.24\n\nrequire example.com/extra v0.0.0\n\nreplace example.com/extra => " + extra + "\n"
		if err := os.WriteFile(alt, []byte(mod), 0o644); err != nil {
			t.Error(err)
			return ""
		}
		return "-modfile=" + alt
	}
	t.Cleanup(func() { ListRetry = nil })
	listRuns := countLists(t)
	for _, c := range []struct {
		name, src string
		lists     int32
	}{
		{"plain", "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(1) }\n", 1},
		{"uses", "package main\n\nimport \"example.com/extra\"\n\nfunc main() { _ = extra.N }\n", 2},
	} {
		dir := writeTree(t, map[string]string{
			"go.mod":  "module example.com/" + c.name + "\n\ngo 1.24\n",
			"main.go": c.src,
		})
		n := listRuns(dir)
		out, err := goCmd(env, dir, "list", "-e", "-export", "-deps", "-f", "{{.ImportPath}} {{if .Error}}ERROR {{.Error.Err}}{{end}}", ".")
		if err != nil || strings.Contains(string(out), "ERROR") {
			t.Errorf("%s: go list -export: %v\n%s", c.name, err, out)
		}
		if got := listRuns(dir) - n; got != c.lists {
			t.Errorf("%s: %d go list runs, want %d", c.name, got, c.lists)
		}
		if c.name == "uses" && !strings.Contains(string(out), "example.com/extra ") {
			t.Errorf("uses: example.com/extra not listed:\n%s", out)
		}
	}
}

// countLists counts the go list commands per directory until the test ends.
func countLists(t *testing.T) func(dir string) int32 {
	var mu sync.Mutex
	n := map[string]int32{}
	f := func(dir string, _ []string) {
		mu.Lock()
		n[dir]++
		mu.Unlock()
	}
	onList.Store(&f)
	t.Cleanup(func() { onList.Store(nil) })
	return func(dir string) int32 {
		mu.Lock()
		defer mu.Unlock()
		return n[dir]
	}
}

// goroutines returns the stacks of all goroutines, for a request that hangs.
func goroutines() string {
	var b strings.Builder
	_ = pprof.Lookup("goroutine").WriteTo(&b, 1)
	return b.String()
}
