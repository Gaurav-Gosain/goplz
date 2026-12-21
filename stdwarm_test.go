package goplz

import (
	"testing"
	"time"
)

// TestInitializeWarmsStdList: initialize starts the go env and the walk of
// GOROOT/src in the background, so the first completion of a bare name
// does not wait for them (0.26 s on the first request before).
func TestInitializeWarmsStdList(t *testing.T) {
	env := testEnv(t)
	sh := NewShared()
	c := startServerWith(t, Config{Env: env, Shared: sh})
	c.call("initialize", map[string]any{"rootUri": pathURI(t.TempDir()), "capabilities": map[string]any{}})
	k := envKey(env)
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		sh.mu.Lock()
		l, ok := sh.std[k]
		sh.mu.Unlock()
		if ok {
			if len(l) == 0 {
				t.Fatal("the std list is empty")
			}
			return
		}
	}
	t.Fatal("no std list 20 s after initialize, with no request that needs it")
}
