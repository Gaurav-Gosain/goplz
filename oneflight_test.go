package goplz

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// heldListing holds the first go list of the imports of a package (the
// listing that a check runs) until release, and counts those listings and
// the checks that start.
type heldListing struct {
	entered chan struct{} // closed when the first listing starts
	lists   atomic.Int32
	checks  atomic.Int32
	hold    chan struct{}
	once    sync.Once
}

// holdListing holds the first go list that names the import path imp.
func holdListing(t *testing.T, imp string) *heldListing {
	h := &heldListing{entered: make(chan struct{}), hold: make(chan struct{})}
	list := func(_ string, args []string) {
		if !slices.Contains(args, "-deps") || !slices.Contains(args, imp) {
			return
		}
		if h.lists.Add(1) == 1 {
			close(h.entered)
			<-h.hold
		}
	}
	check := func(_ int, start bool) {
		if start {
			h.checks.Add(1)
		}
	}
	onList.Store(&list)
	onCheck.Store(&check)
	t.Cleanup(func() {
		h.release()
		onList.Store(nil)
		onCheck.Store(nil)
	})
	return h
}

func (h *heldListing) release() { h.once.Do(func() { close(h.hold) }) }

func (h *heldListing) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-h.entered:
	case <-time.After(20 * time.Second):
		t.Fatalf("no background check listed the imports\n%s", goroutines())
	}
}

// stays waits for d and reports an error as soon as more than lists
// listings or checks checks started.
func (h *heldListing) stays(t *testing.T, what string, lists, checks int32, d time.Duration) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if l, c := h.lists.Load(), h.checks.Load(); l > lists || c > checks {
			t.Errorf("%s: %d listings and %d checks in flight, want %d and %d", what, l, c, lists, checks)
			return
		}
	}
}

const flightSrc = "package a\n\nimport \"fmt\"\n\nfunc F() int { fmt.Println(); return 1 }\n"

func flightTree(t *testing.T) (dir, aFile string) {
	dir = writeTree(t, map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n", "a/a.go": flightSrc})
	return dir, filepath.Join(dir, "a", "a.go")
}

// hoverF asks for the hover of F in text and sends the answer.
func hoverF(t *testing.T, c *client, file, text string) chan string {
	pos := find(t, text, "F", 0, 0)
	ch := make(chan string, 1)
	go func() {
		var h struct{ Contents struct{ Value string } }
		_ = json.Unmarshal(c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(file)}, "position": pos}), &h)
		ch <- h.Contents.Value
	}()
	return ch
}

// TestRequestJoinsCheckInFlight: a request that needs the check that runs
// now in the background waits for it. It starts no second go list and no
// second type check of the same files, in its own session or in another
// one of the daemon, and the client of the other session sees progress too.
func TestRequestJoinsCheckInFlight(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir, aFile := flightTree(t)
	shared := NewShared()
	session := func() *client {
		c := startServerWith(t, Config{Env: env, Shared: shared, Worker: noWorker, Indexer: noIndexer})
		caps := map[string]any{"window": map[string]any{"workDoneProgress": true}}
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": caps})
		return c
	}
	a, b := session(), session()
	h := holdListing(t, "fmt")
	a.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": flightSrc}})
	h.waitEntered(t)
	inA, inB := hoverF(t, a, aFile, flightSrc), hoverF(t, b, aFile, flightSrc)
	h.stays(t, "two hovers during a background check", 1, 1, progressDelay+time.Second)
	h.release()
	for i, ch := range []chan string{inA, inB} {
		if got := <-ch; !strings.Contains(got, "func F() int") {
			t.Errorf("session %d: hover %q, want func F() int in it", i, got)
		}
	}
	time.Sleep(100 * time.Millisecond)
	for i, c := range []*client{a, b} {
		c.mu.Lock()
		got := slices.Clone(c.progress)
		c.mu.Unlock()
		if !slices.Equal(got, []string{"create", "begin", "end"}) {
			t.Errorf("session %d: progress %v, want one create, begin and end", i, got)
		}
	}
}

// TestEditJoinsListingInFlight: a request after an edit needs another
// check, but its imports are those that the go list of the older check
// lists now: it waits for that go list and starts none.
func TestEditJoinsListingInFlight(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir, aFile := flightTree(t)
	c := startServerWith(t, Config{Env: env, Worker: noWorker, Indexer: noIndexer})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	h := holdListing(t, "fmt")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": flightSrc}})
	h.waitEntered(t)
	edited := strings.Replace(flightSrc, "int { fmt.Println(); return 1 }", "string { return fmt.Sprint(1) }", 1)
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2}, "contentChanges": []any{map[string]any{"text": edited}}})
	ch := hoverF(t, c, aFile, edited)
	h.stays(t, "a hover after an edit during the first listing", 1, 1<<20, time.Second)
	h.release()
	if got := <-ch; !strings.Contains(got, "func F() string") {
		t.Errorf("hover %q, want func F() string in it", got)
	}
}

// TestRequestOutlivesDroppedCheck: a heap pause drops the background check
// that a request waits for. The request then runs its own check and gets
// its answer.
func TestRequestOutlivesDroppedCheck(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir, aFile := flightTree(t)
	shared := NewShared()
	var heap atomic.Uint64
	heap.Store(64 << 20)
	shared.heapSource, shared.heapEvery = heap.Load, 10*time.Millisecond
	c := startServerWith(t, Config{Env: env, Shared: shared, Worker: noWorker, Indexer: noIndexer})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	h := holdListing(t, "fmt")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": flightSrc}})
	h.waitEntered(t)
	ch := hoverF(t, c, aFile, flightSrc)
	h.stays(t, "a hover during a background check", 1, 1, 500*time.Millisecond)
	heap.Store(heapPauseAt + 1)
	for start := time.Now(); !shared.heap.paused.Load(); time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatal("the daemon did not pause")
		}
	}
	h.release()
	select {
	case got := <-ch:
		if !strings.Contains(got, "func F() int") {
			t.Errorf("hover %q, want func F() int in it", got)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("the hover got no answer after a pause dropped the check\n%s", goroutines())
	}
}
