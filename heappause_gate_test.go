package goplz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// heapCtl drives the heap reading of a Shared.
type heapCtl struct {
	sh   *Shared
	heap atomic.Uint64
}

func newHeapCtl() *heapCtl {
	h := &heapCtl{sh: NewShared()}
	h.heap.Store(64 << 20)
	h.sh.heapSource = h.heap.Load
	h.sh.heapEvery = 10 * time.Millisecond
	return h
}

// set pauses or resumes the daemon and waits until it has. It needs a
// session: the sampler runs only while one is open.
func (h *heapCtl) set(paused bool) bool {
	if paused {
		h.heap.Store(3 << 30)
	} else {
		h.heap.Store(64 << 20)
	}
	deadline := time.Now().Add(5 * time.Second)
	for h.sh.heap.paused.Load() != paused {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}

// goRun is one go command that goCmd1 started or refused.
type goRun struct {
	dir                  string
	args                 []string
	bg, refused, inPause bool
}

func (g goRun) String() string {
	return fmt.Sprintf("go %s (dir %s, background %v)", strings.Join(g.args, " "), g.dir, g.bg)
}

// goRecord records the go commands of the test.
type goRecord struct {
	mu   sync.Mutex
	runs []goRun
}

// recordGo records each go command, with what paused reports as it starts.
// Then it calls also, if set.
func recordGo(t *testing.T, paused func() bool, also func(goRun)) *goRecord {
	rec := &goRecord{}
	hook := func(dir string, args []string, bg, refused bool) {
		g := goRun{dir: dir, args: slices.Clone(args), bg: bg, refused: refused, inPause: paused()}
		rec.mu.Lock()
		rec.runs = append(rec.runs, g)
		rec.mu.Unlock()
		if also != nil {
			also(g)
		}
	}
	old := onGoCmd.Swap(&hook)
	t.Cleanup(func() { onGoCmd.Store(old) })
	return rec
}

// startedInPause returns the go commands that started in a pause and that
// keep reports true for.
func (rec *goRecord) startedInPause(keep func(goRun) bool) []goRun {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	var out []goRun
	for _, g := range rec.runs {
		if g.inPause && !g.refused && keep(g) {
			out = append(out, g)
		}
	}
	return out
}

const (
	gateMod = "module example.com/m\n\ngo 1.22\n"
	gateA   = "package a\n\nimport \"example.com/m/b\"\n\nvar X = b.B()\n"
	gateB   = "package b\n\nfunc B() int { return 1 }\n"
)

// TestPauseGateWorker: the check of the worker in this process runs no go
// command in a pause, also the go list that ListRetry asks for when the
// pause comes after the first listing. It reports errPaused, not the errors
// of a dependency it could not list. After the resume it checks clean.
func TestPauseGateWorker(t *testing.T) {
	env := append(testEnv(t), "GOARCH="+runtime.GOARCH)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{"go.mod": gateMod, "a/a.go": gateA, "b/b.go": gateB})
	aFile := filepath.Join(dir, "a", "a.go")
	meta, err := pkgFor(env, aFile, "")
	if err != nil {
		t.Fatal(err)
	}
	var paused atomic.Bool
	rec := recordGo(t, paused.Load, nil)
	oldRetry := ListRetry
	t.Cleanup(func() { ListRetry = oldRetry })
	ListRetry = func(d string, _ []string, _ string) string {
		if strings.HasPrefix(d, dir) && !paused.Load() {
			paused.Store(true) // the pause comes after the first listing
			return "-mod=mod"
		}
		return ""
	}
	req := CheckRequest{File: aFile, Env: env, Pkgs: []*pkgMeta{meta}, Exports: map[string]listed{},
		ctx: pauseCtx(context.Background(), paused.Load)}
	res, err := RunCheck(req)
	if !errors.Is(err, errPaused) {
		t.Errorf("a check in a pause: error %v, diagnostics %v; want errPaused", err, res.Diags)
	}
	for _, g := range rec.startedInPause(func(goRun) bool { return true }) {
		t.Errorf("paused: %v started", g)
	}

	ListRetry = oldRetry
	paused.Store(false)
	req.Exports = map[string]listed{}
	res, err = RunCheck(req)
	if err != nil || len(res.Diags) != 0 {
		t.Errorf("resumed: error %v, diagnostics %v; want none", err, res.Diags)
	}
}

// TestHeapPauseColdSession: a session that starts in a pause, with a cold
// environment, starts no go command for its own work: not the go env of
// the completion warmup, not the listing of an open file. A hover from the
// editor runs its go commands and answers.
func TestHeapPauseColdSession(t *testing.T) {
	env := testEnv(t) // no GOARCH: a new realm runs go env
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{"go.mod": gateMod, "a/a.go": gateA, "b/b.go": gateB})
	aFile := filepath.Join(dir, "a", "a.go")
	h := newHeapCtl()
	rec := recordGo(t, h.sh.heap.paused.Load, nil)
	c := startServerWith(t, Config{Env: env, Shared: h.sh, Indexer: noIndexerHeap})
	if !h.set(true) {
		t.Fatal("the daemon did not pause")
	}
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": gateA}})
	time.Sleep(2 * time.Second) // the warmup and the diagnosis of the open file
	for _, g := range rec.startedInPause(func(goRun) bool { return true }) {
		t.Errorf("paused, before any request: %v started", g)
	}
	var hv struct{ Contents struct{ Value string } }
	_ = json.Unmarshal(c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": lspPos{4, 10}}), &hv)
	if !strings.Contains(hv.Contents.Value, "func b.B() int") {
		t.Errorf("paused: hover of b.B: %q", hv.Contents.Value)
	}
	time.Sleep(time.Second)
	for _, g := range rec.startedInPause(func(g goRun) bool { return g.bg }) {
		t.Errorf("paused, after the hover: %v started", g)
	}
}

// TestHeapPauseInCheck: a pause comes while a background check parses, so
// the listing of its import is refused; the daemon resumes before the type
// check ends. The check had no export data for the import: it is not kept
// and not published. After the resume the file has no errors, and a hover
// sees the import.
func TestHeapPauseInCheck(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{"go.mod": gateMod, "a/a.go": gateA, "b/b.go": gateB})
	aFile := filepath.Join(dir, "a", "a.go")
	h := newHeapCtl()
	var pausedOK, resumedOK, parsedOnce atomic.Bool
	var refusals atomic.Int32
	parsed := func(m *pkgMeta) {
		if m.Path == "example.com/m/a" && parsedOnce.CompareAndSwap(false, true) {
			pausedOK.Store(h.set(true))
		}
	}
	oldParsed := onParsed.Swap(&parsed)
	t.Cleanup(func() { onParsed.Store(oldParsed) })
	recordGo(t, h.sh.heap.paused.Load, func(g goRun) {
		// The listing after the parse and the one of the import in the
		// type check are refused; then the daemon resumes.
		if g.refused && strings.HasPrefix(g.dir, dir) && refusals.Add(1) == 2 {
			resumedOK.Store(h.set(false))
		}
	})
	c := startServerWith(t, Config{Env: env, Shared: h.sh, Indexer: noIndexerHeap})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": gateA}})
	c.waitDiags(aFile, func(d []map[string]any) bool { return len(d) == 0 && resumedOK.Load() })
	if !pausedOK.Load() {
		t.Fatal("the daemon did not pause in the check")
	}
	time.Sleep(time.Second) // a later publication of the dropped check
	c.mu.Lock()
	d := c.diags[aFile]
	c.mu.Unlock()
	if len(d) != 0 {
		t.Errorf("resumed: diagnostics of a.go: %v", d)
	}
	var hv struct{ Contents struct{ Value string } }
	_ = json.Unmarshal(c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": lspPos{4, 10}}), &hv)
	if !strings.Contains(hv.Contents.Value, "func b.B() int") {
		t.Errorf("resumed: hover of b.B: %q", hv.Contents.Value)
	}
}

// TestHeapPauseRootWait: a background diagnosis waits for the cache of
// workspace roots, and a pause comes in the wait. Its go env for the root
// does not start.
func TestHeapPauseRootWait(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{"go.mod": gateMod, "a/a.go": gateA, "b/b.go": gateB})
	aFile := filepath.Join(dir, "a", "a.go")
	h := newHeapCtl()
	rec := recordGo(t, h.sh.heap.paused.Load, nil)
	c := startServerWith(t, Config{Env: env, Shared: h.sh, Indexer: noIndexerHeap, Worker: func(CheckRequest) (CheckResult, error) { return CheckResult{}, nil }})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	h.sh.rootMu.Lock()
	locked := true
	defer func() {
		if locked {
			h.sh.rootMu.Unlock()
		}
	}()
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": gateA}})
	time.Sleep(time.Second) // the diagnosis waits for the roots
	if !h.set(true) {
		t.Fatal("the daemon did not pause")
	}
	h.sh.rootMu.Unlock()
	locked = false
	time.Sleep(time.Second)
	for _, g := range rec.startedInPause(func(goRun) bool { return true }) {
		t.Errorf("paused: %v started", g)
	}
}

// TestHeapPauseConfigWorker: a session whose Config names RunCheck as its
// worker gets the pause gate too. The pause comes as the worker starts:
// its check starts no go command.
func TestHeapPauseConfigWorker(t *testing.T) {
	env := testEnv(t) // no GOARCH: the worker's realm runs go env
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{"go.mod": gateMod, "a/a.go": gateA, "b/b.go": gateB})
	aFile := filepath.Join(dir, "a", "a.go")
	h := newHeapCtl()
	rec := recordGo(t, h.sh.heap.paused.Load, nil)
	var once atomic.Bool
	var pausedOK atomic.Bool
	ran := make(chan error, 1)
	worker := func(req CheckRequest) (CheckResult, error) {
		if !once.CompareAndSwap(false, true) {
			return CheckResult{}, nil
		}
		pausedOK.Store(h.set(true))
		res, err := RunCheck(req)
		ran <- err
		return res, err
	}
	c := startServerWith(t, Config{Env: env, Shared: h.sh, Indexer: noIndexerHeap, Worker: worker})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("initialized", map[string]any{})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": gateA}})
	select {
	case err := <-ran:
		if !errors.Is(err, errPaused) {
			t.Errorf("the worker check in a pause: error %v, want errPaused", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("no worker run in 30 s\n%s", goroutines())
	}
	if !pausedOK.Load() {
		t.Fatal("the daemon did not pause")
	}
	for _, g := range rec.startedInPause(func(goRun) bool { return true }) {
		t.Errorf("paused: %v started", g)
	}
}
