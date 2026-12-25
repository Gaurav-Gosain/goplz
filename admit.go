package goplz

import (
	"context"
	"slices"
	"sync"
)

// Background checks (diagnostics after an edit or a save, the importers of
// a changed package, the live check after a worker run) take a share of
// the daemon before they start, and worker runs take a worker slot. A
// shared daemon once ran about ten checks of 500 to 900 files at once for
// its twelve sessions: the kept results had bounds, the checks in flight
// had none, and the heap reached 4.4 GB. Requests from the editor (hover,
// completion) take no share: each session runs one at a time, and they
// must not wait for another session's check.
//
// A share covers the check only: the check runs without the session lock,
// against what the session held when the check was planned (checkJob), and
// the share goes back before the session lock is taken to store and
// publish the result. A wait ends when the session ends; a grant that
// comes with the end of the session goes back at once.

const (
	// bgCap is the weight of the background checks that run at once.
	bgCap = 2
	// bigCheckFiles is the size of a package whose check weighs bgCap: it
	// runs alone.
	bigCheckFiles = 200
	// maxWorkers bounds the worker processes that a daemon runs at once.
	maxWorkers = 2
)

// checkWeight is the share of a check of meta. Every background check
// takes its share by this function, with the meta that it checks.
func checkWeight(meta *pkgMeta) int {
	if len(meta.Files) >= bigCheckFiles {
		return bgCap
	}
	return 1
}

// admission hands out a capacity in order of arrival, so a large holder is
// not held back by a stream of small ones.
type admission struct {
	mu     sync.Mutex
	used   int
	queue  []*admitWaiter
	peak   int   // the most capacity in use at once (tests)
	grants int64 // capacity handed out (tests)
}

type admitWaiter struct {
	w       int
	ready   chan struct{}
	granted bool
}

// grantLocked hands capacity to the waiters at the head of the queue. A
// waiter heavier than the capacity gets it when nothing else is in use.
func (a *admission) grantLocked(capacity int) {
	for len(a.queue) > 0 {
		h := a.queue[0]
		if a.used+h.w > capacity && a.used > 0 {
			return
		}
		a.used += h.w
		a.peak = max(a.peak, a.used)
		a.grants++
		h.granted = true
		close(h.ready)
		a.queue = a.queue[1:]
	}
}

// acquire waits for w of capacity. It returns ok false when ctx ends
// first, or has ended when the grant comes; then it holds nothing. Release
// may run more than once.
func (a *admission) acquire(ctx context.Context, w, capacity int) (release func(), ok bool) {
	wt := &admitWaiter{w: w, ready: make(chan struct{})}
	a.mu.Lock()
	a.queue = append(a.queue, wt)
	a.grantLocked(capacity)
	a.mu.Unlock()
	give := func() {
		a.mu.Lock()
		a.used -= w
		a.grantLocked(capacity)
		a.mu.Unlock()
	}
	select {
	case <-wt.ready:
		if ctx.Err() != nil { // the end and the grant came together
			give()
			return func() {}, false
		}
	case <-ctx.Done():
		a.mu.Lock()
		if !wt.granted {
			a.queue = slices.DeleteFunc(a.queue, func(x *admitWaiter) bool { return x == wt })
			a.grantLocked(capacity) // the waiters behind it may fit now
			a.mu.Unlock()
			return func() {}, false
		}
		a.mu.Unlock()
		give()
		return func() {}, false
	}
	var once sync.Once
	return func() { once.Do(give) }, true
}

// admitBg waits for a share of weight (checkWeight) for a background
// check. ok is false, and the check must not run, when the session ended.
// The caller holds no session lock.
func (sh *Shared) admitBg(ctx context.Context, weight int) (release func(), ok bool) {
	return sh.bg.acquire(ctx, weight, bgCap)
}

// admitWorker waits for a worker slot, as admitBg.
func (sh *Shared) admitWorker(ctx context.Context) (release func(), ok bool) {
	return sh.workers.acquire(ctx, 1, maxWorkers)
}

// admitImporter waits for the daemon's single importer slot: only one
// importer run runs at a time across all sessions.
func (sh *Shared) admitImporter(ctx context.Context) (release func(), ok bool) {
	return sh.importers.acquire(ctx, 1, 1)
}
