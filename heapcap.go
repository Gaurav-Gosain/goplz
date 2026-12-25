package goplz

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"maps"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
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
			sh.parkIdleSessions()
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

// onSessionPark, when set (tests), is called after a session parks and
// releases its exclusive memory.
var onSessionPark atomic.Pointer[func(wsRoot string)]

// editIdle is how long a session may go without an edit before background
// checks stop and the daemon gives back the memory only this session needed.
const editIdle = 10 * time.Minute

func (s *server) now() time.Time {
	if s.cfg.now != nil {
		return s.cfg.now()
	}
	return time.Now()
}

func (s *server) editIdleExpired() bool {
	last := s.lastEditAt.Load()
	return last != 0 && s.now().Sub(time.Unix(0, last)) >= editIdle
}

// idleNow reports whether the session is idle and then records the
// skipped work, under idleMu: a request at the same time either ends the
// idle time first or finds the record (asked).
func (s *server) idleNow() bool {
	s.idleMu.Lock()
	editIdleNow := s.editParked || s.editIdleExpired()
	reqIdleNow := s.idle()
	if !editIdleNow && !reqIdleNow {
		s.idleMu.Unlock()
		return false
	}
	if f := onIdleSkip.Load(); f != nil {
		(*f)()
	}
	s.idleMissed = true // the next request runs it again (asked)
	needPark := editIdleNow && !s.editParked
	s.idleMu.Unlock()
	if needPark {
		s.triggerPark()
	}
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
	return last != 0 && s.now().Sub(time.Unix(0, last)) > after
}

// asked records a message that shows a client at work: a request, or an
// edit of a document. Watch events do not count: other tools make them.
// Read-only requests do not reset the 10-minute edit-idle clock while the
// session is active, but once parked (or expired) any edit or request wakes
// the session and reloads (resync).
func (s *server) asked(m *message) {
	isReq := len(m.ID) != 0 && m.Method != ""
	isEdit := m.Method == "textDocument/didOpen" || m.Method == "textDocument/didChange" || m.Method == "textDocument/didSave"
	isClose := m.Method == "textDocument/didClose"
	if !isReq && !isEdit && !isClose {
		return
	}
	now := s.now().UnixNano()
	s.idleMu.Lock()
	s.lastAsk.Store(now)
	wasParked := s.editParked
	expired := s.editIdleExpired()
	if isEdit || ((isReq || isClose) && (wasParked || expired)) {
		s.lastEditAt.Store(now)
		s.editParked = false
	}
	missed := s.idleMissed || wasParked
	s.idleMissed = false
	s.idleMu.Unlock()
	if missed && !s.noBackground() {
		go s.resync()
	}
}

func (s *server) triggerPark() {
	if s.parking.CompareAndSwap(false, true) {
		go func() {
			defer s.parking.Store(false)
			s.park()
		}()
	}
}

// parkIdleSessions schedules parking for every live session that has seen
// no edit for editIdle without blocking the heap sampler on any session lock.
func (sh *Shared) parkIdleSessions() {
	h := &sh.heap
	h.mu.Lock()
	sessions := slices.Collect(maps.Keys(h.sessions))
	h.mu.Unlock()
	for _, s := range sessions {
		s.idleMu.Lock()
		need := !s.editParked && s.editIdleExpired()
		s.idleMu.Unlock()
		if need {
			s.triggerPark()
		}
	}
}

// park stops background work for a session without an edit for editIdle
// and gives back the memory that only this session needed.
func (s *server) park() {
	defer s.guard("park")
	if !s.mu.TryLock() {
		return // busy with a request; the next tick retries
	}
	s.idleMu.Lock()
	if s.editParked || !s.editIdleExpired() {
		s.idleMu.Unlock()
		s.mu.Unlock()
		return
	}
	s.editParked = true
	s.idleMissed = true
	s.idleMu.Unlock()

	s.cancelImportersLocked()
	for k, t := range s.timers {
		t.Stop()
		delete(s.timers, k)
	}

	env := envKey(s.cfg.Env)
	rk := env + "\x00" + s.wsRoot
	wsRoot := s.wsRoot
	graphKeys := map[string]bool{}
	if s.wsRoot != "" {
		graphKeys[s.wsRoot+"\x00"+env] = true
	}
	for _, root := range s.roots {
		if root != "" {
			graphKeys[root+"\x00"+env] = true
		}
	}
	if s.realm != nil {
		if s.realm.root != "" {
			graphKeys[s.realm.root+"\x00"+env] = true
		}
		if s.realm.base != nil && s.realm.base.root != "" {
			graphKeys[s.realm.base.root+"\x00"+env] = true
		}
	}
	slotPrefix := fmt.Sprintf("%p\x00", s)

	// Clear session-private caches; open documents stay in s.docs.
	s.realm = nil
	s.cache = nil
	s.metas = map[string]*pkgMeta{}
	s.parsed = map[string]*ast.File{}
	s.pfset = token.NewFileSet()
	s.srcPkgs = nil
	s.dirImps = nil
	s.worker = map[string]map[string][]diag{}
	s.workerVer = map[string]map[string]int{}
	for id := range s.wgen {
		s.wgen[id]++
	}
	s.mu.Unlock()

	if s.cfg.Shared != nil {
		s.cfg.Shared.releaseSessionMemory(s, slotPrefix, rk, graphKeys)
	}
	if f := onSessionPark.Load(); f != nil {
		(*f)(wsRoot)
	}
}

// releaseSessionMemory drops shared checks, realms, and workspace graphs
// that only s needed (no other active, unparked session uses them).
func (sh *Shared) releaseSessionMemory(s *server, slotPrefix, rk string, graphKeys map[string]bool) {
	sh.rootMu.Lock()
	rootsSnap := maps.Clone(sh.roots)
	sh.rootMu.Unlock()

	if r := rootsSnap[rk]; r != "" {
		env, _, _ := strings.Cut(rk, "\x00")
		graphKeys[r+"\x00"+env] = true
	}

	sh.heap.mu.Lock()
	others := make([]*server, 0, len(sh.heap.sessions))
	for other := range sh.heap.sessions {
		if other != s {
			others = append(others, other)
		}
	}
	sh.heap.mu.Unlock()

	otherRealms := map[string]bool{}
	otherGraphs := map[string]bool{}
	otherChecks := map[string]bool{}
	for _, other := range others {
		other.idleMu.Lock()
		parked := other.editParked
		other.idleMu.Unlock()
		if parked {
			continue
		}
		other.mu.Lock()
		oEnv := envKey(other.cfg.Env)
		oRK := oEnv + "\x00" + other.wsRoot
		otherRealms[oRK] = true
		if other.wsRoot != "" {
			otherGraphs[other.wsRoot+"\x00"+oEnv] = true
		}
		if r := rootsSnap[oRK]; r != "" {
			otherGraphs[r+"\x00"+oEnv] = true
		}
		for _, r := range other.roots {
			if r != "" {
				otherGraphs[r+"\x00"+oEnv] = true
			}
		}
		if other.realm != nil {
			if other.realm.root != "" {
				otherGraphs[other.realm.root+"\x00"+oEnv] = true
			}
			if other.realm.base != nil && other.realm.base.root != "" {
				otherGraphs[other.realm.base.root+"\x00"+oEnv] = true
			}
		}
		for _, e := range other.cache {
			otherChecks[e.skey] = true
		}
		other.mu.Unlock()
	}

	dropped := false
	sh.mu.Lock()
	before := len(sh.checks)
	sh.checks = slices.DeleteFunc(sh.checks, func(e sharedCheck) bool {
		return strings.HasPrefix(e.slot, slotPrefix) && !otherChecks[e.key]
	})
	if len(sh.checks) < before {
		dropped = true
	}
	if !otherRealms[rk] {
		if _, ok := sh.realms[rk]; ok {
			delete(sh.realms, rk)
			dropped = true
		}
	}
	sh.mu.Unlock()

	if sh.idx != nil && len(graphKeys) > 0 {
		sh.idx.mu.Lock()
		for gk := range graphKeys {
			if otherGraphs[gk] {
				continue
			}
			if e, ok := sh.idx.graphs[gk]; ok {
				delete(sh.idx.graphs, gk)
				if e != nil && e.g != nil {
					delete(sh.idx.keys, e.g)
				}
				dropped = true
			}
		}
		sh.idx.mu.Unlock()
	}

	if dropped {
		runtime.GC()
		debug.FreeOSMemory()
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
	oldMetas := s.metas
	s.metas = map[string]*pkgMeta{}
	s.cache = nil
	s.cancelImportersLocked()
	s.lastImpAPI = map[string]string{}
	s.lastFarImpAPI = map[string]string{}
	s.impCheckedDirect = map[string]map[string]bool{}
	if s.impForce == nil {
		s.impForce = map[string]bool{}
	}
	for p, d := range s.docs {
		if !strings.HasSuffix(p, "_test.go") && d.everDeclChanged {
			if _, ok := s.impQueue[p]; !ok {
				s.impQueue[p] = false
			}
		}
	}
	for p := range s.impQueue {
		s.impForce[p] = true
		if m := oldMetas[p]; m != nil {
			s.lastImpAPI[m.ID] = ""
			s.lastFarImpAPI[m.ID] = ""
		}
	}
	reschedImp := len(s.impQueue) > 0
	impGen := s.editGen
	var impDelay time.Duration
	if reschedImp {
		if rem := s.importerDelay() - time.Since(s.lastEdit); rem > 0 {
			impDelay = rem
		}
	}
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
	if reschedImp {
		s.scheduleImporters(impGen, impDelay)
	}
}

// errPaused is what a background check returns when the daemon paused
// while it waited.
var errPaused = errors.New("background checks paused")
