package goplz

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The checks that sessions keep stay bounded however often they edit and
// open files of a big package: one entry per session and package, and the
// heap after GC a few times that of the first check. Before the bound, 6
// edits and 8 opened files kept 16 checks and 13 times that heap.
func TestCheckCacheBounded(t *testing.T) {
	env := testEnv(t)
	dir, names := bigTree(t, 300)
	sh := NewShared()
	// Whole-package checks and indexes run in child processes of the
	// daemon; here they do nothing, so the heap is the daemon's.
	cfg := Config{Env: env, Shared: sh,
		Worker:  func(CheckRequest) (CheckResult, error) { return CheckResult{}, nil },
		Indexer: func(IndexRequest) ([]*Index, error) { return nil, nil }}
	a := startServerWith(t, cfg)
	b := startServerWith(t, cfg)
	for _, c := range []*client{a, b} {
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	}
	open := func(c *client, name string) (string, string) {
		p := filepath.Join(dir, name)
		src, _ := os.ReadFile(p)
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(p), "languageId": "go", "version": 1, "text": string(src)}})
		return p, string(src)
	}
	hover := func(c *client, p, src, needle string) {
		c.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(p)}, "position": find(t, src, needle, 0, 1)})
	}
	// settled returns the heap once background checks are done.
	settled := func() uint64 {
		prev := heapMB()
		for range 40 {
			time.Sleep(250 * time.Millisecond)
			h := heapMB()
			if h <= prev+prev/20 && h+h/20 >= prev {
				return h
			}
			prev = h
		}
		return prev
	}
	pa, sa := open(a, names[0])
	hover(a, pa, sa, "strings.Repeat")
	first := settled()
	pb, sb := open(b, names[1])
	hover(b, pb, sb, "strings.Repeat")
	pu, su := open(b, "user/u.go")
	hover(b, pu, su, "F0000a")
	for i := range 6 {
		sa += fmt.Sprintf("\nfunc New%d() {}\n", i)
		a.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(pa), "version": 2 + i},
			"contentChanges": []any{map[string]any{"text": sa}}})
		hover(a, pa, sa, "strings.Repeat")
		hover(b, pu, su, "F0000a")
	}
	for i := 2; i < 10; i++ {
		p, s := open(a, names[i])
		hover(a, p, s, "strings.Repeat")
	}
	last := settled()
	sh.mu.Lock()
	n := len(sh.checks)
	sh.mu.Unlock()
	t.Logf("heap after the first check %d MB, at the end %d MB, %d shared checks", first, last, n)
	if n > 3 {
		t.Errorf("%d shared checks, want at most 3: a and b of big, b of user", n)
	}
	if last > 6*max(first, 8) {
		t.Errorf("heap %d MB at the end, over 6 times the %d MB after the first check", last, first)
	}
	// The byte bound keeps only the newest entry when one is over it.
	defer func(v int64) { sharedCheckBytes = v }(sharedCheckBytes)
	sharedCheckBytes = 1
	p, s := open(a, names[10])
	hover(a, p, s, "strings.Repeat")
	sh.mu.Lock()
	n = len(sh.checks)
	sh.mu.Unlock()
	if n != 1 {
		t.Errorf("%d shared checks over the byte bound, want 1", n)
	}
}

// bigTree writes a module with package big of n files and package user that
// imports it.
func bigTree(t *testing.T, n int) (string, []string) {
	files := map[string]string{"go.mod": "module example.com/m\n\ngo 1.22\n",
		"user/u.go": "package user\n\nimport \"example.com/m/big\"\n\nvar X = big.F0000a(1)\n"}
	var names []string
	for i := range n {
		var b strings.Builder
		fmt.Fprintf(&b, "package big\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\n")
		for j, s := range []string{"a", "b", "c", "d", "e", "f"} {
			fmt.Fprintf(&b, "type T%04d%s struct{ A, B int; S string; M map[string][]int }\n\n", i, s)
			fmt.Fprintf(&b, "func F%04d%s(x int) string {\n\tv := T%04d%s{A: x, B: %d, S: strings.Repeat(\"x\", x)}\n\tfor k := range v.A {\n\t\tif k%%2 == 0 {\n\t\t\tv.S += fmt.Sprint(k, v.B)\n\t\t}\n\t}\n\treturn v.S\n}\n\n", i, s, i, s, j)
		}
		name := fmt.Sprintf("big/f%04d.go", i)
		files[name] = b.String()
		names = append(names, name)
	}
	return writeTree(t, files), names
}

func heapMB() uint64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapInuse >> 20
}
