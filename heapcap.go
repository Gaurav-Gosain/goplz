package goplz

import (
	"context"
	"errors"
	"maps"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// A shared daemon once held 4.4 GB for hours: its sessions ran about ten
// background checks of 500 to 900 files at once. Over heapPauseAt of live
// heap the daemon pauses its background work: no diagnose, worker run or
// importer check starts, and the work that would start is dropped, not
// kept. Requests from the editor still run. Under heapResumeAt each live
// session diagnoses its open packages and their importers once, against
// its documents of that time (resync).
//
// One goroutine reads the heap, at most once per heapSampleEvery, and
// only while the daemon has a session: a read of the heap stops the world
// in marmot's runtime, so no decision reads it on its own.
const (
	heapPauseAt     = 2 << 30
	heapResumeAt    = 3 << 29
	heapSampleEvery = time.Second
)

// heapPause is the pause state of a daemon and the sessions it resyncs.
type heapPause struct {
	paused   atomic.Bool
	mu       sync.Mutex
	sessions map[*server]bool
	stop     chan struct{} // the sampler runs while this is set
}

// heapNow is the live heap of the daemon (a test sets its own source).
func (sh *Shared) heapNow() uint64 {
	if sh.heapSource != nil {
		return sh.heapSource()
	}
	return liveHeap()
}

// join adds a session to the daemon and starts the heap sampler for the
// first one; leave takes it out and stops the sampler after the last one.
func (sh *Shared) join(s *server) {
	h := &sh.heap
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions == nil {
		h.sessions = map[*server]bool{}
	}
	h.sessions[s] = true
	if h.stop == nil {
		h.stop = make(chan struct{})
		go sh.sampleHeap(h.stop)
	}
}

func (sh *Shared) leave(s *server) {
	h := &sh.heap
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.sessions, s)
	if len(h.sessions) == 0 && h.stop != nil {
		close(h.stop)
		h.stop = nil
	}
}

func (sh *Shared) sampleHeap(stop chan struct{}) {
	every := sh.heapEvery
	if every <= 0 {
		every = heapSampleEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			sh.heapStep(stop, sh.heapNow())
		}
	}
}

// heapStep pauses or resumes background work for a live heap of live. A
// sampler that leave stopped acts no more, also when a new one runs.
func (sh *Shared) heapStep(stop chan struct{}, live uint64) {
	h := &sh.heap
	h.mu.Lock()
	paused := h.paused.Load()
	if h.stop != stop || !paused && live <= heapPauseAt || paused && live >= heapResumeAt {
		h.mu.Unlock()
		return
	}
	h.paused.Store(!paused)
	sessions := slices.Collect(maps.Keys(h.sessions))
	h.mu.Unlock()
	var logf func(string, ...any)
	if len(sessions) > 0 {
		logf = sessions[0].cfg.Log
	}
	if !paused {
		if logf != nil {
			logf("live heap %d MB is over %d MB: background checks pause", live>>20, heapPauseAt>>20)
		}
		// What the daemon can make again goes; the pause keeps it gone.
		sh.dropIdle(0)
		sh.idx.dropIdleGraphs(time.Minute)
		debug.FreeOSMemory()
		return
	}
	if logf != nil {
		logf("live heap %d MB is under %d MB: background checks resume in %d sessions", live>>20, heapResumeAt>>20, len(sessions))
	}
	for _, s := range sessions {
		go s.resync()
	}
}

// noBackground reports whether background work must not start now: the
// session ended or the daemon paused. Each background path asks it before
// each expensive step and after each wait for a lock.
func (s *server) noBackground() bool {
	if s.ctx != nil && s.ctx.Err() != nil || s.cfg.Shared.heap.paused.Load() {
		return true
	}
	return s.idleNow()
}

// onIdleSkip, when set (tests), is called when a session finds itself
// idle, before it records the skipped work.
var onIdleSkip atomic.Pointer[func()]

// idleNow reports whether the session is idle and then records the
// skipped work, under idleMu: a request at the same time either ends the
// idle time first or finds the record (asked).
func (s *server) idleNow() bool {
	s.idleMu.Lock()
	defer s.idleMu.Unlock()
	if !s.idle() {
		return false
	}
	if f := onIdleSkip.Load(); f != nil {
		(*f)()
	}
	s.idleMissed = true // the next request runs it again (asked)
	return true
}

// sessionIdle is how long a session runs background work after the last
// request of its client. Idle editors of a shared daemon (agents that
// stopped) kept it at a full core for hours: each change on disk made
// them check the packages of their open files again.
const sessionIdle = 2 * time.Minute

// idle reports whether the client of the session asked nothing for
// sessionIdle.
func (s *server) idle() bool {
	after := sessionIdle
	if f := s.cfg.idleAfter; f != nil {
		after = f()
	}
	last := s.lastAsk.Load()
	return last != 0 && time.Since(time.Unix(0, last)) > after
}

// asked records a message that shows a client at work: a request, or an
// edit of a document. Watch events do not count: other tools make them.
// After an idle time that skipped work, the session reloads (resync).
func (s *server) asked(m *message) {
	switch {
	case len(m.ID) != 0 && m.Method != "":
	case m.Method == "textDocument/didOpen", m.Method == "textDocument/didChange",
		m.Method == "textDocument/didSave", m.Method == "textDocument/didClose":
	default:
		return
	}
	s.idleMu.Lock()
	s.lastAsk.Store(time.Now().UnixNano())
	missed := s.idleMissed
	s.idleMissed = false
	s.idleMu.Unlock()
	if missed && !s.noBackground() {
		go s.resync()
	}
}

// goCtx is the context of the go commands of the session's work: for
// background work (bg) none starts while the daemon is paused, whatever
// path it takes (goCmd1 refuses it).
func (s *server) goCtx(bg bool) context.Context {
	if !bg {
		return s.bgCtx() // stops with the session
	}
	return pauseCtx(s.bgCtx(), s.noBackground)
}

// resync reloads the session after a pause, as on the first open of
// its documents: it drops the package listing, the kept checks and the
// worker results, clears every published diagnostic, and diagnoses each
// open document once, with the worker. A worker run from before the pause
// that ends later publishes nothing (its generation is old). Closed
// importers that a change in the pause broke get their errors at the next
// change of their package or of an open importer.
func (s *server) resync() {
	defer s.guard("resync")
	if s.noBackground() {
		return
	}
	s.mu.Lock()
	if s.noBackground() {
		s.mu.Unlock()
		return
	}
	s.metas = map[string]*pkgMeta{}
	s.cache = nil
	s.cancelImportersLocked()
	s.impQueue = map[string]bool{}
	for id := range s.wgen {
		s.wgen[id]++
	}
	s.worker = map[string]map[string][]diag{}
	s.workerVer = map[string]map[string]int{}
	for _, f := range slices.Sorted(maps.Keys(s.shown)) {
		if s.shown[f] {
			s.publish(f, nil, nil)
		}
	}
	s.shown, s.pubVer = map[string]bool{}, map[string]int{}
	paths := slices.Sorted(maps.Keys(s.docs))
	s.mu.Unlock()
	for _, p := range paths {
		s.schedule(p, 0, true)
	}
}

// errPaused is what a background check returns when the daemon paused
// while it waited.
var errPaused = errors.New("background checks paused")
