package goplz

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Requests to check a package while a check of it runs merge into one more
// run. Before, each save started its own worker and its own diagnose: on a
// large module whose check takes minutes, they piled up behind the session
// lock without end, and the shared daemon grew to gigabytes.
func TestWorkerRunsMerge(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	src := "package a\n\nfunc A() int { return 1 }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": src,
	})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	var inflight, most, total atomic.Int32
	c := startServerWith(t, Config{Env: env, Worker: func(req CheckRequest) (CheckResult, error) {
		total.Add(1)
		n := inflight.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		defer inflight.Add(-1)
		<-release
		return RunCheck(req)
	}})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	f := filepath.Join(dir, "a", "a.go")
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
	for start := time.Now(); total.Load() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 20*time.Second {
			t.Fatal("no worker run after didOpen")
		}
	}
	const saves = 10
	for range saves {
		c.notify("textDocument/didSave", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}})
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(time.Second)
	if n := most.Load(); n > 1 {
		t.Errorf("%d worker runs of one package ran at once, want 1", n)
	}
	once.Do(func() { close(release) })
	time.Sleep(3 * time.Second)
	if n := total.Load(); n > 2 {
		t.Errorf("%d worker runs for 1 open and %d saves during the first run, want at most 2", n, saves)
	}
	c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}, "position": find(t, src, "A()", 0, 0)})
}
