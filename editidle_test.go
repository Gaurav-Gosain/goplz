package goplz

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// TestEditIdleParksAndReleasesMemory verifies that a session without an edit
// for 10 minutes (even if read-only requests arrive in between):
// - runs no background checks;
// - drops shared checks, realm, and workspace graph that only it needed,
//   while keeping memory shared with another active session;
// - resumes background work on the next request or edit.
func TestEditIdleParksAndReleasesMemory(t *testing.T) {
	if editIdle != 10*time.Minute {
		t.Fatalf("editIdle = %v, want 10m", editIdle)
	}
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package a\n\nfunc F() int { return 1 }\n"
	dirA := writeTree(t, map[string]string{"go.mod": "module example.com/ma\n\ngo 1.22\n", "a/a.go": src})
	dirB := writeTree(t, map[string]string{"go.mod": "module example.com/mb\n\ngo 1.22\n", "a/a.go": src})
	fileA := filepath.Join(dirA, "a", "a.go")
	fileB := filepath.Join(dirB, "a", "a.go")
	realA, realB := realDir(dirA), realDir(dirB)

	sh := NewShared()
	sh.heapEvery = 10 * time.Millisecond

	parkedCh := make(chan string, 10)
	parkHook := func(wsRoot string) {
		parkedCh <- wsRoot
	}
	oldPark := onSessionPark.Swap(&parkHook)
	t.Cleanup(func() { onSessionPark.Store(oldPark) })

	waitPark := func(wantRoot string) {
		t.Helper()
		deadline := time.After(15 * time.Second)
		for {
			select {
			case r := <-parkedCh:
				if r == wantRoot {
					return
				}
			case <-deadline:
				t.Fatalf("session for %s did not park in 15 s\n%s", wantRoot, goroutines())
			}
		}
	}

	clockA := newFakeClock()
	clockB := newFakeClock()
	clockC := newFakeClock()

	var runsA atomic.Int32
	wokeA := make(chan struct{}, 10)
	workerA := func(req CheckRequest) (CheckResult, error) {
		runsA.Add(1)
		select {
		case wokeA <- struct{}{}:
		default:
		}
		return CheckResult{Package: req.Pkgs[0].ID}, nil
	}
	workerBC := func(req CheckRequest) (CheckResult, error) {
		return CheckResult{Package: req.Pkgs[0].ID}, nil
	}

	startSess := func(dir, file string, clk *fakeClock, w func(CheckRequest) (CheckResult, error)) *client {
		c := startServerWith(t, Config{
			Env:     env,
			Shared:  sh,
			Worker:  w,
			Indexer: noIndexer,
			now:     clk.now,
		})
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		c.notify("initialized", map[string]any{})
		c.notify("textDocument/didOpen", map[string]any{
			"textDocument": map[string]any{"uri": pathURI(file), "languageId": "go", "version": 1, "text": src},
		})
		c.waitDiags(file, func(ds []map[string]any) bool { return len(ds) == 0 })
		c.call("workspace/symbol", map[string]any{"query": "F"})
		return c
	}

	cA := startSess(dirA, fileA, clockA, workerA)
	cB := startSess(dirB, fileB, clockB, workerBC)
	_ = startSess(dirB, fileB, clockC, workerBC)
	// Drain initial worker run of A.
	select {
	case <-wokeA:
	case <-time.After(15 * time.Second):
		t.Fatalf("session A initial worker did not run\n%s", goroutines())
	}

	envK := envKey(env)
	rkA := envK + "\x00" + realA
	rkB := envK + "\x00" + realB
	gkA := realA + "\x00" + envK
	gkB := realB + "\x00" + envK

	hasRealm := func(rk string) bool {
		sh.mu.Lock()
		defer sh.mu.Unlock()
		_, ok := sh.realms[rk]
		return ok
	}
	hasGraph := func(gk string) bool {
		sh.idx.mu.Lock()
		defer sh.idx.mu.Unlock()
		_, ok := sh.idx.graphs[gk]
		return ok
	}
	checksForPkg := func(pkgPath string) int {
		sh.mu.Lock()
		defer sh.mu.Unlock()
		n := 0
		for _, e := range sh.checks {
			if e.c != nil && e.c.meta != nil && e.c.meta.Path == pkgPath {
				n++
			}
		}
		return n
	}

	if !hasRealm(rkA) || !hasGraph(gkA) || checksForPkg("example.com/ma/a") == 0 {
		t.Fatalf("before park: realmA=%v graphA=%v checksA=%d, want all present", hasRealm(rkA), hasGraph(gkA), checksForPkg("example.com/ma/a"))
	}
	if !hasRealm(rkB) || !hasGraph(gkB) {
		t.Fatalf("before park: realmB=%v graphB=%v, want both present", hasRealm(rkB), hasGraph(gkB))
	}

	// Advance A 9 minutes and send a read-only request: sessionIdle (2 m)
	// stays reset, but the 10-minute edit-idle clock must NOT reset.
	clockA.advance(9 * time.Minute)
	cA.call("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": pathURI(fileA)}})
	clockA.advance(time.Minute + 5*time.Second) // 10m05s since edit, 1m05s since request
	waitPark(realA)

	// Exclusive memory of A is released; B/C's memory stays.
	if hasRealm(rkA) || hasGraph(gkA) || checksForPkg("example.com/ma/a") != 0 {
		t.Errorf("after A parked: realmA=%v graphA=%v checksA=%d, want all released", hasRealm(rkA), hasGraph(gkA), checksForPkg("example.com/ma/a"))
	}
	if !hasRealm(rkB) || !hasGraph(gkB) || checksForPkg("example.com/mb/a") == 0 {
		t.Errorf("after A parked: realmB=%v graphB=%v checksB=%d, want all kept", hasRealm(rkB), hasGraph(gkB), checksForPkg("example.com/mb/a"))
	}

	// While parked, watch events do not run background checks on A.
	beforeRuns := runsA.Load()
	cA.notify("workspace/didChangeWatchedFiles", map[string]any{
		"changes": []any{map[string]any{"uri": pathURI(fileA), "type": 2}},
	})
	// Verify no worker ran (use a short sync check on B, not A, since any
	// request on A would wake A).
	cB.call("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": pathURI(fileB)}})
	if got := runsA.Load() - beforeRuns; got != 0 {
		t.Errorf("parked session A ran %d worker checks, want 0", got)
	}

	// Next request wakes A and restarts background checks.
	cA.call("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": pathURI(fileA)}})
	select {
	case <-wokeA:
	case <-time.After(15 * time.Second):
		t.Fatalf("session A did not resume background work after request\n%s", goroutines())
	}

	// Park A again and verify an edit wakes it too.
	clockA.advance(10*time.Minute + 5*time.Second)
	waitPark(realA)
	for len(wokeA) > 0 {
		<-wokeA
	}
	cA.notify("textDocument/didChange", map[string]any{
		"textDocument":   map[string]any{"uri": pathURI(fileA), "version": 2},
		"contentChanges": []any{map[string]any{"text": "package a\n\nfunc F() int { return 2 }\n"}},
	})
	select {
	case <-wokeA:
	case <-time.After(15 * time.Second):
		t.Fatalf("session A did not resume background work after edit\n%s", goroutines())
	}

	// Shared workspace memory: parking B keeps dirB while C is active,
	// then parking C releases dirB too.
	clockB.advance(10*time.Minute + 5*time.Second)
	waitPark(realB)
	if !hasRealm(rkB) || !hasGraph(gkB) {
		t.Errorf("after only B parked: realmB=%v graphB=%v, want kept for active C", hasRealm(rkB), hasGraph(gkB))
	}
	clockC.advance(10*time.Minute + 5*time.Second)
	waitPark(realB)
	if hasRealm(rkB) || hasGraph(gkB) {
		t.Errorf("after both B and C parked: realmB=%v graphB=%v, want released", hasRealm(rkB), hasGraph(gkB))
	}
}

// TestHeapSamplerNotBlockedBySessionLock verifies that parking an edit-idle
// session does not block the heap sampler when a session holds s.mu (e.g.
// during a slow go list), so a heap pause still triggers promptly.
func TestHeapSamplerNotBlockedBySessionLock(t *testing.T) {
	sh := NewShared()
	var heap atomic.Uint64
	var reads atomic.Int64
	heap.Store(64 << 20)
	sh.heapSource = func() uint64 {
		reads.Add(1)
		return heap.Load()
	}
	sh.heapEvery = 10 * time.Millisecond

	clk := newFakeClock()
	s := &server{
		cfg:    Config{Shared: sh, Log: func(string, ...any) {}, now: clk.now},
		end:    make(chan struct{}),
		wsRoot: "/tmp/locked-session",
		timers: map[string]*time.Timer{},
		roots:  map[string]string{},
		wgen:   map[string]int{},
	}
	s.lastEditAt.Store(clk.now().UnixNano())
	s.lastAsk.Store(clk.now().UnixNano())

	parkedCh := make(chan string, 1)
	parkHook := func(wsRoot string) {
		if wsRoot == s.wsRoot {
			select {
			case parkedCh <- wsRoot:
			default:
			}
		}
	}
	oldPark := onSessionPark.Swap(&parkHook)
	t.Cleanup(func() { onSessionPark.Store(oldPark) })

	// Hold s.mu while the session becomes edit-idle and confirm the sampler
	// keeps stepping past parkIdleSessions, then crosses heapPauseAt.
	s.mu.Lock()
	sh.join(s)
	defer sh.leave(s)

	clk.advance(10*time.Minute + 5*time.Second)
	r0 := reads.Load()
	tickDeadline := time.Now().Add(5 * time.Second)
	for reads.Load() < r0+3 {
		if time.Now().After(tickDeadline) {
			s.mu.Unlock()
			t.Fatal("heap sampler blocked on parkIdleSessions while s.mu was held")
		}
		time.Sleep(5 * time.Millisecond)
	}
	heap.Store(3 << 30)

	deadline := time.Now().Add(5 * time.Second)
	for !sh.heap.paused.Load() {
		if time.Now().After(deadline) {
			s.mu.Unlock()
			t.Fatal("heap sampler blocked on locked session; heap pause did not trigger")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Releasing s.mu lets the next tick park the session.
	s.mu.Unlock()
	select {
	case <-parkedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("session did not park after releasing s.mu")
	}
}
