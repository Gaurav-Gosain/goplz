package goplz

import (
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// A first load that runs longer than progressDelay shows as work done
// progress in a client that takes it, and not in one that does not.
func TestProgressOfSlowLoad(t *testing.T) {
	for _, takes := range []bool{true, false} {
		env := testEnv(t)
		src := "package a\n\nimport \"fmt\"\n\nfunc F() int { fmt.Println(); return 1 }\n"
		dir := writeTree(t, map[string]string{
			"go.mod": "module example.com/m\n\ngo 1.22\n",
			"a/a.go": src,
		})
		// The second go list is the check's listing of the imports.
		var n atomic.Int32
		slow := func(string, []string) {
			if n.Add(1) == 2 {
				time.Sleep(progressDelay + 200*time.Millisecond)
			}
		}
		onList.Store(&slow)
		c := startServer(t, env)
		caps := map[string]any{"window": map[string]any{"workDoneProgress": takes}}
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": caps})
		aFile := filepath.Join(dir, "a", "a.go")
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": src}})
		c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": find(t, src, "F", 0, 0)})
		onList.Store(nil)
		time.Sleep(100 * time.Millisecond)
		c.mu.Lock()
		got := slices.Clone(c.progress)
		c.mu.Unlock()
		if takes {
			i := slices.Index(got, "begin")
			if i < 1 || got[i-1] != "create" || !slices.Contains(got[i:], "end") {
				t.Errorf("progress: got %v, want create, begin and end", got)
			}
		} else if len(got) > 0 {
			t.Errorf("progress sent to a client that does not take it: %v", got)
		}
	}
}
