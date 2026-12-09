package goplz

import (
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// While one session's check waits for go list (a cold build cache can make
// that take a minute), another session answers from the checks it has.
// Before stale was atomic, the second session waited for the realm lock
// under Shared.mu, and so did every session after it.
func TestSlowLoadLeavesOtherSessions(t *testing.T) {
	env := testEnv(t)
	aSrc := "package a\n\nimport \"strings\"\n\nfunc A() string { return strings.ToUpper(\"a\") }\n"
	cSrc := "package c\n\nimport \"fmt\"\n\nfunc C() string { return fmt.Sprint(1) }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aSrc,
		"c/c.go": cSrc,
	})
	sh := NewShared()
	a := startServerWith(t, Config{Env: env, Shared: sh})
	b := startServerWith(t, Config{Env: env, Shared: sh})
	for _, c := range []*client{a, b} {
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	}
	aFile, cFile := filepath.Join(dir, "a", "a.go"), filepath.Join(dir, "c", "c.go")
	b.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(cFile), "languageId": "go", "version": 1, "text": cSrc}})
	atC := map[string]any{"textDocument": map[string]any{"uri": pathURI(cFile)}, "position": find(t, cSrc, "Sprint", 0, 0)}
	b.call("textDocument/hover", atC)

	// The listing of the export data of package a's imports, which a check
	// runs, waits until release.
	release := make(chan struct{})
	var waiting atomic.Int32
	// The paths compare resolved: TMPDIR can be a symbolic link.
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return p
	}
	aDir := real(filepath.Dir(aFile))
	hook := func(d string, args []string) {
		if real(d) == aDir && slices.Contains(args, "-export") {
			waiting.Add(1)
			<-release
		}
	}
	onList.Store(&hook)
	defer onList.Store(nil)
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	a.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aSrc}})
	go a.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": find(t, aSrc, "ToUpper", 0, 0)})
	for start := time.Now(); waiting.Load() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatal("no listing of the imports of package a")
		}
	}
	// a's check is in its go list.
	time.Sleep(200 * time.Millisecond)
	done := make(chan struct{})
	go func() {
		b.call("textDocument/hover", atC)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Errorf("a hover in another session waited for the slow load\n%s", goroutines())
	}
	close(release)
	released = true
	<-done
}
