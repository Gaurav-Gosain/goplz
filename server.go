package goplz

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Config sets up a server.
type Config struct {
	// Env is the environment of the go command.
	Env []string
	// Log, if set, gets one line per event worth a trace.
	Log func(format string, args ...any)
	// Worker runs a whole-package check. Nil runs it in this process
	// (tests); the goplz command runs it in a child process.
	Worker func(CheckRequest) (CheckResult, error)
	// NoMemoryLimit leaves the garbage collector settings alone (tests and
	// the daemon, which sets them once).
	NoMemoryLimit bool
	// Shared, if set, holds state that sessions of one daemon share.
	Shared *Shared
	// Indexer computes package indexes. Nil runs it in this process
	// (tests); the goplz command runs it in child processes.
	Indexer func(IndexRequest) ([]*Index, error)
	// removeTemp, if set, removes the session's temp directory in place of
	// os.RemoveAll (tests).
	removeTemp func(string) error
	// idleAfter, if set, gives the idle time in place of sessionIdle
	// (tests: they change it during a session).
	idleAfter func() time.Duration
	// importerAfter, if set, gives the quiet time before closed importer
	// checks start in place of importerQuiet (tests).
	importerAfter func() time.Duration
	// now, if set, replaces time.Now for session idle clocks (tests).
	now func() time.Time
	// writeTimeout, if set, bounds each write to a client connection
	// (tests).
	writeTimeout time.Duration
}

// Shared is what the sessions of one process share: realms of imported
// packages, by environment, for sessions without unsaved documents.
type Shared struct {
	checks []sharedCheck // most recent first; under mu
	rootMu sync.Mutex
	roots  map[string]string // directory -> workspace root, by environment
	mu     sync.Mutex
	realms map[string]*realm
	idx    *sharedIndex
	std    map[string][]string      // standard library import paths by environment
	ctxs   map[string]build.Context // build context by environment
	ctxMu  sync.Mutex               // held while a build context is made

	heapSource func() uint64 // the live heap (tests); nil: liveHeap
	heapEvery  time.Duration // how often the heap is read (tests); 0: heapSampleEvery
	heap       heapPause
	bg         admission               // the background checks in flight
	flights    map[string]*checkFlight // the checks in flight by checkJob.skey; under mu
	watchMu    sync.Mutex              // held while a watch event acts (actOnChange)
	watched    map[string]watchState   // file states at the last watch event acted on, by realm key and path; under mu
	workers    admission               // the worker runs in flight
	importers  admission               // one importer run at a time for the whole daemon
}

// NewShared returns an empty Shared.
func NewShared() *Shared {
	return &Shared{realms: map[string]*realm{}, idx: &sharedIndex{store: newSegStore(""), hasher: &hasher{files: map[string]fileHash{}}, graphs: map[string]*graphEntry{}, keys: map[*graph]*keys{}}}
}

// sharedChecks bounds the checked packages that the sessions share, by
// count and by estimated heap; the newest entry stays whatever its size. A
// package of 500 files costs over 100 MB, so a count alone lets the daemon
// grow far past its memory limit.
var sharedCheckBytes int64 = 128 << 20 // a var for tests

const (
	sharedChecks = 16
	// checkCost is the heap of a check per byte of parsed source (syntax
	// trees, objects and type info), measured after GC.
	checkCost = 40
	// checkIdle drops checks that no session asked for in this time.
	checkIdle = 5 * time.Minute
)

type sharedCheck struct {
	key  string
	slot string // session and package: one entry each
	c    *checked
	cost int64 // estimated heap
	used time.Time
}

func (sh *Shared) check(key string) *checked {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	for i, e := range sh.checks {
		if e.key == key {
			e.used = time.Now()
			sh.checks = slices.Insert(slices.Delete(sh.checks, i, i+1), 0, e)
			return e.c
		}
	}
	return nil
}

// keep adds c under key; it replaces the entry of the same slot, an older
// version of the same files, which no session asks for again.
func (sh *Shared) keep(key, slot string, c *checked) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.checks = slices.DeleteFunc(sh.checks, func(e sharedCheck) bool { return e.slot == slot })
	cost := int64(c.fset.Base()) * checkCost
	sh.checks = slices.Insert(sh.checks, 0, sharedCheck{key, slot, c, cost, time.Now()})
	total := int64(0)
	for i, e := range sh.checks {
		total += e.cost
		if i > 0 && (i >= sharedChecks || total > sharedCheckBytes) {
			clear(sh.checks[i:])
			sh.checks = sh.checks[:i]
			break
		}
	}
}

// dropIdle drops the checks that no session asked for in idle; it reports
// whether it dropped any.
func (sh *Shared) dropIdle(idle time.Duration) bool {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	n := len(sh.checks)
	sh.checks = slices.DeleteFunc(sh.checks, func(e sharedCheck) bool { return time.Since(e.used) > idle })
	return len(sh.checks) < n
}

// checkBytes returns the estimated heap of the shared checks.
func (sh *Shared) checkBytes() int64 {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	var n int64
	for _, e := range sh.checks {
		n += e.cost
	}
	return n
}

// rootOf returns the workspace root of dir, cached.
func (sh *Shared) rootOf(env []string, dir string) string {
	r, _ := sh.rootOfCtx(context.Background(), env, dir)
	return r
}

// rootOfCtx is rootOf for the work of ctx. A refused go env (errPaused) is
// not cached.
func (sh *Shared) rootOfCtx(ctx context.Context, env []string, dir string) (string, error) {
	k := envKey(env) + "\x00" + dir
	sh.rootMu.Lock()
	r, ok := sh.roots[k]
	sh.rootMu.Unlock()
	if ok {
		return r, nil
	}
	r, err := workspaceRootCtx(ctx, env, dir)
	if err != nil {
		return "", err
	}
	sh.rootMu.Lock()
	if sh.roots == nil {
		sh.roots = map[string]string{}
	}
	sh.roots[k] = r
	sh.rootMu.Unlock()
	return r, nil
}

func envKey(env []string) string {
	var keep []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "GO") || strings.HasPrefix(kv, "CGO_") || strings.HasPrefix(kv, "PATH=") || strings.HasPrefix(kv, "HOME=") {
			keep = append(keep, kv)
		}
	}
	slices.Sort(keep)
	return strings.Join(keep, "\x00")
}

// doc is an open document.
type doc struct {
	text    []byte
	version int
	decl    string // declHash of text at declVer
	declVer int
	// workerDecl is decl when declarations were last seen.
	workerDecl string
	// everDeclChanged is true once declHash changed since didOpen.
	everDeclChanged bool
	// impBaseline is text at didOpen, for the initial exported API baseline.
	impBaseline []byte
	// impCheckedText is text at the last completed direct importer check.
	impCheckedText []byte
}

type server struct {
	cfg       Config
	out       lspOut
	workDone  atomic.Bool  // the client takes work done progress
	snippets  atomic.Bool  // the client takes snippets in completions
	lineFold  atomic.Bool  // the client folds whole lines only (lineFoldingOnly)
	goprivate *string      // GOPRIVATE of the session, read on the first document link request
	testLens  atomic.Bool  // the client turned on the "test" code lens
	hints     atomic.Int64 // the inlay hint kinds the client turned on (hint* bits)
	// end closes when a panic ended the session (endSession).
	end chan struct{}
	// ctx ends with the session (Serve returns): the go commands of the
	// lens commands run in it.
	ctx context.Context
	// runs holds the lens commands that run now (executeCommand).
	runs sync.Map
	// folders are the workspace folders of the session (initialize), real
	// paths; the lens commands run inside them only.
	folders []string
	endOnce sync.Once
	mu      sync.Mutex
	docs    map[string]*doc
	metas   map[string]*pkgMeta // by file
	realm   *realm
	tmp     string
	cache   []sessionCheck               // most recent first
	worker  map[string]map[string][]diag // package ID -> file -> diagnostics
	wgen    map[string]int               // package ID -> generation of the worker run
	pgen    map[string]int               // package ID -> generation of the live diagnostics
	// lastAsk is when the client last asked (asked), in Unix ns;
	// lastEditAt is when the client last edited (or woke from edit-idle);
	// idleMissed: background work was skipped as idle since;
	// editParked: the session went editIdle without an edit and released
	// its memory. idleMu orders them.
	lastAsk    atomic.Int64
	lastEditAt atomic.Int64
	parking    atomic.Bool
	idleMu     sync.Mutex
	idleMissed bool
	editParked bool
	wdone      map[string]int             // package ID -> generation of the last worker result
	shown      map[string]bool            // files with diagnostics published
	timers     map[string]*time.Timer     // package ID -> pending diagnose
	files      map[string]map[string]bool // package ID -> its files (for publishing)
	parsed     map[string]*ast.File       // declaration files parsed for hover (small cache)
	srcPkgs    map[string]*srcPkg         // directory -> members read from source (completion)
	dirImps    map[string]*dirImports     // directory -> imports of its files (completion)
	pfset      *token.FileSet
	gorootDir  string
	roots         map[string]string         // file -> workspace root
	wsRoot        string                    // the client's root folder
	editGen       uint64                    // incremented on every didChange
	lastEdit      time.Time                 // time of the last didChange
	impQueue      map[string]bool           // file -> saved since last edit
	impCtx        context.Context           // context of current editGen's importer runs
	impCancel     context.CancelFunc        // cancels impCtx on a new edit or resync
	lastImpAPI       map[string]string          // package ID -> exported API at last direct importer check
	lastFarImpAPI    map[string]string          // package ID -> exported API at last far importer check
	impForce         map[string]bool            // file -> force importer check after resync (skip impBaseline)
	impCheckedDirect map[string]map[string]bool // package ID -> direct importer IDs checked in prior batches of editGen
	diagBusy         map[string]*diagRun        // file -> its diagnose run in flight
	workBusy      map[string]*workRun       // package IDs -> their worker run in flight
	workerVer     map[string]map[string]int // package ID -> open file -> version the worker saw
	pubVer        map[string]int            // open file -> version of the last publish
}

const maxChecked = 8

// sessionCheck finds a shared check without hashing the documents again.
// It holds no check: the shared entries are what bound the heap.
type sessionCheck struct {
	key   string
	meta  *pkgMeta
	realm *realm
	skey  string
}

// cleanups counts the removals of temp directories of ended sessions.
var cleanups sync.WaitGroup

// WaitCleanup waits at most d for the temp directories of ended sessions to
// go away. The goplz command calls it before it exits.
func WaitCleanup(d time.Duration) {
	done := make(chan struct{})
	go func() {
		cleanups.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// Serve runs the server on one client connection until exit or EOF.
func Serve(cfg Config, in io.Reader, out io.Writer) error {
	if cfg.Log == nil {
		cfg.Log = func(string, ...any) {}
	}
	if cfg.Env == nil {
		cfg.Env = os.Environ()
	}
	if cfg.Shared == nil {
		cfg.Shared = NewShared()
	}
	if !cfg.NoMemoryLimit {
		debug.SetGCPercent(50)
		debug.SetMemoryLimit(256 << 20)
	}
	tmp, err := os.MkdirTemp("", "goplz-")
	if err != nil {
		return err
	}
	rm := cfg.removeTemp
	if rm == nil {
		rm = os.RemoveAll
	}
	defer func() {
		// The removal runs on after the session ends: an rmdir on a
		// stalled disk once held up the exit for over 10 s.
		cleanups.Add(1)
		go func() {
			defer cleanups.Done()
			_ = rm(tmp)
		}()
	}()
	var ow *OutWriter
	var o lspOut = &writer{w: out}
	if c, ok := out.(net.Conn); ok {
		// A write to the client never blocks the session: one goroutine
		// writes, each write with a deadline.
		ow = NewOutWriter(c, 0, cfg.writeTimeout)
		o = ow
	}
	s := &server{cfg: cfg, out: o, docs: map[string]*doc{}, metas: map[string]*pkgMeta{}, tmp: tmp,
		worker: map[string]map[string][]diag{}, wgen: map[string]int{}, pgen: map[string]int{}, wdone: map[string]int{}, shown: map[string]bool{}, timers: map[string]*time.Timer{},
		files: map[string]map[string]bool{}, parsed: map[string]*ast.File{}, pfset: token.NewFileSet(), roots: map[string]string{}, pubVer: map[string]int{}, impQueue: map[string]bool{}, lastImpAPI: map[string]string{}, lastFarImpAPI: map[string]string{}, impForce: map[string]bool{}, impCheckedDirect: map[string]map[string]bool{}, diagBusy: map[string]*diagRun{}, workBusy: map[string]*workRun{}, workerVer: map[string]map[string]int{}}
	s.end = make(chan struct{})
	nowNs := s.now().UnixNano()
	s.lastAsk.Store(nowNs)
	s.lastEditAt.Store(nowNs)
	defer s.stopTimers()
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	defer cancel()
	cfg.Shared.join(s)
	defer cfg.Shared.leave(s)
	if ow != nil {
		// The writer closes first on every return: no output after the
		// session ends.
		defer ow.Close()
		// A write that fails or times out ends the session at once, also
		// while a request handler runs: its background work stops.
		go func() {
			select {
			case <-ow.done:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	msgs, errc := make(chan *message), make(chan error, 1)
	go func() {
		r := newReader(in)
		for {
			m, err := r.read()
			if err != nil {
				errc <- err
				return
			}
			select {
			case msgs <- m:
			case <-s.end:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		select {
		case <-s.end:
			return errSessionEnded
		case <-ctx.Done():
			return errClientGone
		case err := <-errc:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case m := <-msgs:
			if m.Method == "exit" {
				return nil
			}
			s.handle(m)
		}
	}
}

// stopTimers stops the pending diagnose runs: none starts after the
// session ends. After a panic that holds the session lock the timers stay:
// their runs wait on that lock for good and write nothing.
func (s *server) stopTimers() {
	if !s.mu.TryLock() {
		return
	}
	defer s.mu.Unlock()
	s.cancelImportersLocked()
	for k, t := range s.timers {
		t.Stop()
		delete(s.timers, k)
	}
}

// errClientGone is what Serve returns when a write to the client failed or
// timed out.
var errClientGone = errors.New("the client stopped reading: its session ends")

// errSessionEnded is what Serve returns when a panic ended the session.
var errSessionEnded = errors.New("the session ended after an internal error; the editor starts a new one")

func (s *server) reply(m *message, result any, err error) {
	if !m.isRequest() {
		return
	}
	resp := message{JSONRPC: "2.0", ID: m.ID}
	if errors.Is(err, errNoModule) {
		// No answer for a file outside a module: its diagnostic says why.
		result, err = nil, nil
	}
	if err != nil {
		resp.Error = &rpcError{Code: -32603, Message: err.Error()}
	} else {
		resp.Result = raw(result)
	}
	_ = s.out.write(resp)
}

type tdParams struct {
	TextDocument struct {
		URI     string `json:"uri"`
		Text    string `json:"text"`
		Version int    `json:"version"`
	} `json:"textDocument"`
	Position       lspPos `json:"position"`
	ContentChanges []struct {
		Range *lspRange `json:"range"`
		Text  string    `json:"text"`
	} `json:"contentChanges"`
}

// guard, deferred first in a goroutine or timer callback of a session,
// keeps a panic there from ending the daemon and every session in it: it
// logs the panic and ends only this session (endSession).
func (s *server) guard(what string) {
	if e := recover(); e != nil {
		s.cfg.Log("panic in %s: %v\n%s", what, e, debug.Stack())
		s.endSession()
	}
}

// endSession ends the session after a panic. Its state may be half
// updated, so it must not answer again; the editor starts a new session,
// which builds its state from disk. The realm it shares with other sessions
// may be half updated too, so it is marked stale, unless the panicking code
// still holds the session lock (then the realm is out of reach, and the
// panic came from code that only reads it).
func (s *server) endSession() {
	s.endOnce.Do(func() {
		if s.mu.TryLock() {
			s.dropRealm()
			s.mu.Unlock()
		}
		close(s.end)
	})
}

// replyQuery evaluates a read-only request while holding the session lock.
// A query can leave caches or its shared realm partly updated, but it does
// not change the open documents. Drop those caches and answer an internal
// error so the same editor session can rebuild them on its next request.
func (s *server) replyQuery(m *message, query func() (any, error)) {
	result, err := func() (result any, err error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		defer func() {
			if e := recover(); e != nil {
				if !m.isRequest() {
					panic(e)
				}
				s.cfg.Log("panic in %s: %v\n%s", m.Method, e, debug.Stack())
				s.dropRealm()
				s.staleGraphs()
				s.cache = nil
				s.metas = map[string]*pkgMeta{}
				s.parsed = map[string]*ast.File{}
				s.pfset = token.NewFileSet()
				s.srcPkgs, s.dirImps = nil, nil
				s.roots = map[string]string{}
				result, err = nil, fmt.Errorf("internal error in %s: %v", m.Method, e)
			}
		}()
		return query()
	}()
	s.reply(m, result, err)
}

func (s *server) handle(m *message) {
	defer func() {
		if e := recover(); e != nil {
			s.cfg.Log("panic in %s: %v\n%s", m.Method, e, debug.Stack())
			s.reply(m, nil, fmt.Errorf("internal error in %s: %v", m.Method, e))
			s.endSession()
		}
	}()
	s.asked(m)
	var p tdParams
	_ = json.Unmarshal(m.Params, &p)
	path := realPath(uriPath(p.TextDocument.URI))
	switch m.Method {
	case "initialize":
		var ip struct {
			Capabilities struct {
				Window struct {
					WorkDoneProgress bool `json:"workDoneProgress"`
				} `json:"window"`
				TextDocument struct {
					FoldingRange struct {
						LineFoldingOnly bool `json:"lineFoldingOnly"`
					} `json:"foldingRange"`
					Completion struct {
						CompletionItem struct {
							SnippetSupport bool `json:"snippetSupport"`
						} `json:"completionItem"`
					} `json:"completion"`
				} `json:"textDocument"`
			} `json:"capabilities"`
			InitializationOptions struct {
				Codelenses map[string]bool `json:"codelenses"`
				Hints      map[string]bool `json:"hints"`
			} `json:"initializationOptions"`
			RootURI          string `json:"rootUri"`
			WorkspaceFolders []struct {
				URI string `json:"uri"`
			} `json:"workspaceFolders"`
		}
		_ = json.Unmarshal(m.Params, &ip)
		s.workDone.Store(ip.Capabilities.Window.WorkDoneProgress)
		s.snippets.Store(ip.Capabilities.TextDocument.Completion.CompletionItem.SnippetSupport)
		s.lineFold.Store(ip.Capabilities.TextDocument.FoldingRange.LineFoldingOnly)
		s.testLens.Store(ip.InitializationOptions.Codelenses["test"])
		s.hints.Store(int64(hintSet(ip.InitializationOptions.Hints)))
		if ip.RootURI == "" && len(ip.WorkspaceFolders) > 0 {
			ip.RootURI = ip.WorkspaceFolders[0].URI
		}
		var folders []string
		for _, u := range append([]string{ip.RootURI}, func() (us []string) {
			for _, f := range ip.WorkspaceFolders {
				us = append(us, f.URI)
			}
			return us
		}()...) {
			if p := uriPath(u); filepath.IsAbs(p) {
				folders = append(folders, realDir(p))
			}
		}
		s.mu.Lock()
		s.folders = folders
		s.mu.Unlock()
		if ip.RootURI != "" {
			s.mu.Lock()
			s.wsRoot = realDir(uriPath(ip.RootURI))
			s.mu.Unlock()
		}
		s.reply(m, map[string]any{
			"capabilities": map[string]any{
				"textDocumentSync":                map[string]any{"openClose": true, "change": 1, "save": map[string]any{"includeText": false}},
				"definitionProvider":              true,
				"hoverProvider":                   true,
				"referencesProvider":              true,
				"implementationProvider":          true,
				"typeDefinitionProvider":          true,
				"documentHighlightProvider":       true,
				"documentFormattingProvider":      true,
				"documentRangeFormattingProvider": true,
				"signatureHelpProvider":           map[string]any{"triggerCharacters": []string{"(", ","}},
				"renameProvider":                  map[string]any{"prepareProvider": true},
				"documentSymbolProvider":          true,
				"workspaceSymbolProvider":         true,
				"completionProvider":              map[string]any{"triggerCharacters": []string{"."}},
				"codeActionProvider":              map[string]any{"codeActionKinds": codeActionKinds},
				"inlayHintProvider":               true,
				"callHierarchyProvider":           true,
				"typeHierarchyProvider":           true,
				"foldingRangeProvider":            true,
				"selectionRangeProvider":          true,
				"documentLinkProvider":            map[string]any{},
				"codeLensProvider":                map[string]any{},
				"executeCommandProvider":          map[string]any{"commands": lensCommands},
				"semanticTokensProvider": map[string]any{
					"legend": map[string]any{"tokenTypes": semTypes, "tokenModifiers": semMods},
					"full":   true,
					"range":  true,
				},
			},
			"serverInfo": map[string]any{"name": "goplz"},
		}, nil)
		// The go env and the walk of GOROOT/src for completion, before the
		// first completion asks; it waits for them only if they are not done.
		go func() {
			// Not in a heap pause: the first completion loads them.
			if _, err := s.buildContextCtx(s.goCtx(true)); err == nil {
				s.stdPackages()
			}
		}()
	case "initialized", "$/cancelRequest", "workspace/didChangeConfiguration", "$/setTrace":
	case "shutdown":
		s.reply(m, nil, nil)
	case "textDocument/didOpen":
		if !strings.HasSuffix(path, ".go") {
			return
		}
		s.mu.Lock()
		d := &doc{text: []byte(p.TextDocument.Text), version: p.TextDocument.Version}
		d.decl, d.declVer = declHash(path, d.text), d.version
		d.workerDecl = d.decl
		d.impBaseline, d.impCheckedText = d.text, d.text
		s.docs[path] = d
		s.staleFor(path)
		s.mu.Unlock()
		s.schedule(path, 0, true)
	case "textDocument/didChange":
		s.mu.Lock()
		d := s.docs[path]
		if d == nil {
			s.mu.Unlock()
			return
		}
		for _, ch := range p.ContentChanges {
			if ch.Range == nil {
				d.text = []byte(ch.Text)
				continue
			}
			a := offsetOf(d.text, ch.Range.Start.Line, byteCol(lineAt(d.text, ch.Range.Start.Line), ch.Range.Start.Character))
			b := offsetOf(d.text, ch.Range.End.Line, byteCol(lineAt(d.text, ch.Range.End.Line), ch.Range.End.Character))
			d.text = slices.Concat(d.text[:a], []byte(ch.Text), d.text[b:])
		}
		d.version = p.TextDocument.Version
		d.decl, d.declVer = declHash(path, d.text), d.version
		declChanged := d.decl != d.workerDecl
		if declChanged {
			d.workerDecl = d.decl
			d.everDeclChanged = true
		}
		s.staleFor(path)
		// Every edit in this session cancels in-flight closed importer
		// checks and restarts the quiet window.
		s.editGen++
		s.lastEdit = time.Now()
		s.impCheckedDirect = map[string]map[string]bool{}
		s.cancelImportersLocked()
		if !strings.HasSuffix(path, "_test.go") {
			if declChanged {
				s.impQueue[path] = false
			} else if _, queued := s.impQueue[path]; queued {
				s.impQueue[path] = false
			}
		}
		reschedImp := len(s.impQueue) > 0
		impGen := s.editGen
		s.mu.Unlock()
		if reschedImp {
			s.scheduleImporters(impGen, s.importerDelay())
		}
		// The open file now; the whole package (other files, analyzers) when
		// typing pauses.
		s.schedule(path, 300*time.Millisecond, false)
		if declChanged {
			// Open files of other packages may use the changed declarations.
			s.mu.Lock()
			others := []string{}
			for f := range s.docs {
				if m := s.metas[f]; f != path && (m == nil || !slices.Contains(m.Files, path)) {
					others = append(others, f)
				}
			}
			s.mu.Unlock()
			for _, f := range others {
				s.schedule(f, 300*time.Millisecond, false)
			}
			s.scheduleWorker(path, 500*time.Millisecond)
		} else {
			s.scheduleWorker(path, 2*time.Second)
		}
	case "textDocument/didSave":
		s.mu.Lock()
		s.staleGraphs()
		s.dropRealm()
		s.metas = map[string]*pkgMeta{}
		var reschedImp bool
		var impGen uint64
		var impDelay time.Duration
		if !strings.HasSuffix(path, "_test.go") {
			if d := s.docs[path]; d != nil && d.everDeclChanged {
				s.impQueue[path] = true
				reschedImp = true
				impGen = s.editGen
				if rem := s.importerDelay() - time.Since(s.lastEdit); rem > 0 {
					impDelay = rem
				}
			}
		}
		s.mu.Unlock()
		s.schedule(path, 0, true)
		if reschedImp {
			s.scheduleImporters(impGen, impDelay)
		}
	case "textDocument/didClose":
		s.mu.Lock()
		var reschedImp bool
		var impGen uint64
		var impDelay time.Duration
		if !strings.HasSuffix(path, "_test.go") {
			if d := s.docs[path]; d != nil && d.everDeclChanged {
				s.impQueue[path] = true
				reschedImp = true
				impGen = s.editGen
				if rem := s.importerDelay() - time.Since(s.lastEdit); rem > 0 {
					impDelay = rem
				}
			} else if !s.impQueue[path] {
				delete(s.impQueue, path)
			}
		}
		delete(s.docs, path)
		s.staleFor(path)
		s.mu.Unlock()
		s.schedule(path, 0, false)
		if reschedImp {
			s.scheduleImporters(impGen, impDelay)
		}
	case "workspace/didChangeWatchedFiles":
		var wp struct {
			Changes []struct {
				URI string `json:"uri"`
			} `json:"changes"`
		}
		_ = json.Unmarshal(m.Params, &wp)
		stamps := map[string]watchStamp{}
		for _, c := range wp.Changes {
			p := uriPath(c.URI)
			stamps[p] = watchStampOf(p)
		}
		// The shared realm and the graphs once per change; the session's
		// own listing and checks on every event.
		acted := s.actOnChange(stamps)
		s.mu.Lock()
		if acted {
			// actOnChange marked the shared realm stale. Only the
			// session's pointer goes here: a realm that another session
			// made after that stays.
			s.realm = nil
		}
		s.metas = map[string]*pkgMeta{}
		s.cache = nil
		s.srcPkgs, s.dirImps = nil, nil
		s.mu.Unlock()
	case "textDocument/definition":
		s.replyQuery(m, func() (any, error) {
			return s.definition(path, p.Position)
		})
	case "textDocument/typeDefinition":
		s.replyQuery(m, func() (any, error) {
			return s.typeDefinition(path, p.Position)
		})
	case "textDocument/documentHighlight":
		s.replyQuery(m, func() (any, error) {
			return s.documentHighlight(path, p.Position)
		})
	case "textDocument/signatureHelp":
		s.replyQuery(m, func() (any, error) {
			return s.signatureHelp(path, p.Position)
		})
	case "textDocument/formatting":
		s.replyQuery(m, func() (any, error) {
			return s.formatting(path)
		})
	case "textDocument/rangeFormatting":
		var rp struct {
			Range lspRange `json:"range"`
		}
		_ = json.Unmarshal(m.Params, &rp)
		s.replyQuery(m, func() (any, error) {
			return s.rangeFormatting(path, rp.Range)
		})
	case "textDocument/codeAction":
		var cp struct {
			Range   lspRange `json:"range"`
			Context struct {
				Only        []string `json:"only"`
				TriggerKind int      `json:"triggerKind"`
			} `json:"context"`
		}
		_ = json.Unmarshal(m.Params, &cp)
		s.replyQuery(m, func() (any, error) {
			return s.codeActions(p.TextDocument.URI, path, cp.Range, cp.Context.Only, cp.Context.TriggerKind == 1)
		})
	case "workspace/symbol":
		var wp struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(m.Params, &wp)
		s.replyQuery(m, func() (any, error) {
			return s.workspaceSymbols(wp.Query)
		})
	case "textDocument/documentSymbol":
		s.replyQuery(m, func() (any, error) {
			return s.documentSymbols(path)
		})
	case "textDocument/completion":
		s.replyQuery(m, func() (any, error) {
			return s.completion(path, p.Position)
		})
	case "textDocument/references":
		var rp struct {
			Context struct {
				IncludeDeclaration bool `json:"includeDeclaration"`
			} `json:"context"`
		}
		_ = json.Unmarshal(m.Params, &rp)
		s.replyQuery(m, func() (any, error) {
			return s.references(path, p.Position, rp.Context.IncludeDeclaration)
		})
	case "textDocument/implementation":
		s.replyQuery(m, func() (any, error) {
			return s.implementation(path, p.Position)
		})
	case "textDocument/rename":
		var rp struct {
			NewName string `json:"newName"`
		}
		_ = json.Unmarshal(m.Params, &rp)
		s.replyQuery(m, func() (any, error) {
			return s.rename(path, p.Position, rp.NewName)
		})
	case "textDocument/inlayHint":
		var ip struct {
			Range lspRange `json:"range"`
		}
		_ = json.Unmarshal(m.Params, &ip)
		s.replyQuery(m, func() (any, error) {
			return s.inlayHints(path, ip.Range)
		})
	case "textDocument/semanticTokens/full":
		s.replyQuery(m, func() (any, error) {
			return s.semanticTokens(path, 0, -1)
		})
	case "textDocument/semanticTokens/range":
		var rp struct {
			Range lspRange `json:"range"`
		}
		_ = json.Unmarshal(m.Params, &rp)
		s.replyQuery(m, func() (any, error) {
			return s.semanticTokens(path, rp.Range.Start.Line, rp.Range.End.Line)
		})
	case "textDocument/prepareCallHierarchy":
		s.replyQuery(m, func() (any, error) {
			return s.prepareCallHierarchy(path, p.Position)
		})
	case "textDocument/prepareTypeHierarchy":
		s.replyQuery(m, func() (any, error) {
			return s.prepareTypeHierarchy(path, p.Position)
		})
	case "typeHierarchy/supertypes", "typeHierarchy/subtypes":
		var tp struct {
			Item typeItem `json:"item"`
		}
		_ = json.Unmarshal(m.Params, &tp)
		s.replyQuery(m, func() (any, error) {
			return s.typeRelations(tp.Item, m.Method == "typeHierarchy/supertypes")
		})
	case "callHierarchy/incomingCalls", "callHierarchy/outgoingCalls":
		var cp struct {
			Item callItem `json:"item"`
		}
		_ = json.Unmarshal(m.Params, &cp)
		s.replyQuery(m, func() (any, error) {
			if m.Method == "callHierarchy/incomingCalls" {
				return s.incomingCalls(cp.Item)
			}
			return s.outgoingCalls(cp.Item)
		})
	case "textDocument/foldingRange":
		s.replyQuery(m, func() (any, error) {
			return s.foldingRanges(path, s.lineFold.Load())
		})
	case "textDocument/selectionRange":
		var sp struct {
			Positions []lspPos `json:"positions"`
		}
		_ = json.Unmarshal(m.Params, &sp)
		s.replyQuery(m, func() (any, error) {
			return s.selectionRanges(path, sp.Positions)
		})
	case "textDocument/prepareRename":
		s.replyQuery(m, func() (any, error) {
			return s.prepareRename(path, p.Position)
		})
	case "textDocument/documentLink":
		s.replyQuery(m, func() (any, error) {
			return s.documentLinks(path)
		})
	case "textDocument/codeLens":
		s.replyQuery(m, func() (any, error) {
			return s.codeLenses(p.TextDocument.URI, path)
		})
	case "workspace/executeCommand":
		var ep struct {
			Command   string            `json:"command"`
			Arguments []json.RawMessage `json:"arguments"`
		}
		_ = json.Unmarshal(m.Params, &ep)
		res, err := func() (any, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.executeCommand(ep.Command, ep.Arguments)
		}()
		s.reply(m, res, err)
	case "textDocument/hover":
		s.replyQuery(m, func() (any, error) {
			return s.hover(path, p.Position)
		})
	default:
		if m.isRequest() {
			_ = s.out.write(message{JSONRPC: "2.0", ID: m.ID, Error: &rpcError{Code: -32601, Message: "method not supported: " + m.Method}})
		}
	}
}

// staleFor drops what an edit of path invalidates: checked packages that
// contain it. The realm stays: getRealm makes a new one only when the
// declarations of the unsaved documents change.
func (s *server) staleFor(path string) {
	s.index().gen.Add(1)
	s.cache = slices.DeleteFunc(s.cache, func(e sessionCheck) bool { return slices.Contains(e.meta.Files, path) })
}

// dropRealm forgets the realm; a shared one is marked stale for every
// session.
func (s *server) dropRealm() {
	if r := s.realm; r != nil {
		if r.base != nil {
			r = r.base
		}
		r.stale.Store(true)
	}
	s.realm = nil
}

func (s *server) source(path string) ([]byte, bool) {
	if d := s.docs[path]; d != nil {
		return d.text, true
	}
	b, err := os.ReadFile(path)
	return b, err == nil
}

// getRealm returns the realm of the session: the shared realm of its root
// folder, or, with unsaved documents, a child of it that reads their
// packages from source. Edits inside function bodies keep the child.
func (s *server) getRealm() *realm {
	r, err := s.getRealmCtx(s.goCtx(false))
	if err != nil {
		// The session ends (its go env stopped): a realm of its own, not
		// shared, so that the request can finish.
		return newRealmSizes(s.cfg.Env, "", types.SizesFor("gc", runtime.GOARCH))
	}
	return r
}

// rootOf is Shared.rootOf with the session's context: a refused go env
// gives dir and is not cached.
func (s *server) rootOf(dir string) string {
	r, err := s.cfg.Shared.rootOfCtx(s.goCtx(false), s.cfg.Env, dir)
	if err != nil {
		return dir
	}
	return r
}

// getRealmCtx is getRealm for the work of ctx: errPaused when a go env for
// a new shared realm is refused.
func (s *server) getRealmCtx(ctx context.Context) (*realm, error) {
	base, err := s.baseRealm(ctx)
	if err != nil {
		return nil, err
	}
	dirty := s.dirtyDocs()
	if len(dirty) == 0 {
		s.realm = base
		return base, nil
	}
	fromSource := map[string]bool{}
	var parts []string
	for _, p := range slices.Sorted(maps.Keys(dirty)) {
		d := s.docs[p]
		if d == nil {
			continue
		}
		if d.declVer != d.version || d.decl == "" {
			d.decl, d.declVer = declHash(p, d.text), d.version
		}
		parts = append(parts, p+" "+d.decl)
		if m := s.metas[p]; m != nil {
			fromSource[m.Path] = true
		}
	}
	key := strings.Join(parts, "\x00")
	if r := s.realm; r != nil && r.base == base && r.key == key && !r.isStale() {
		return r, nil
	}
	// The child loads packages under its own lock, also when the session
	// lock is free (importer checks run beside new edits): it reads the
	// documents as they were here, not the live map. A change to a
	// declaration changes the key and makes a new child.
	snap := make(map[string][]byte, len(s.docs))
	for p, d := range s.docs {
		snap[p] = d.text
	}
	s.realm = base.child(fromSource, func(p string) ([]byte, bool) {
		if t, ok := snap[p]; ok {
			return t, true
		}
		b, err := os.ReadFile(p)
		return b, err == nil
	}, key)
	return s.realm, nil
}

// baseRealm returns the shared realm of the session's root folder and
// environment: worktrees of a module have the same import paths but their
// own export data.
func (s *server) baseRealm(ctx context.Context) (*realm, error) {
	sh := s.cfg.Shared
	k := envKey(s.cfg.Env) + "\x00" + s.wsRoot
	sh.mu.Lock()
	defer sh.mu.Unlock()
	r := sh.realms[k]
	if r == nil || r.isStale() {
		var err error
		if r, err = newRealmCtx(ctx, s.cfg.Env, ""); err != nil {
			return nil, err
		}
		if s.wsRoot != "" {
			if r.root, err = sh.rootOfCtx(ctx, s.cfg.Env, s.wsRoot); err != nil {
				return nil, err
			}
		}
		s.seedRealm(r)
		sh.realms[k] = r
	}
	r.used.Store(time.Now().UnixNano())
	sh.trimRealms(k)
	return r, nil
}

// sharedRealmBytes bounds the export data that the shared realms read: each
// workspace root (every worktree of a module) has a realm with its own copy
// of the imported packages. The importer reads export data lazily, so a
// realm holds about a fifth of its export bytes in the heap (goplz itself:
// 64 MB of export files, 12 MB of heap): 384 MiB is about 70 MB of heap,
// one or two big realms beside the one in use. A var for tests.
var sharedRealmBytes int64 = 384 << 20

// realmIdle is how long a realm no session asked for stays.
const realmIdle = 10 * time.Minute

// sharedHeapBudget bounds the live heap that the shared realms may push
// the daemon to (the daemon sets a 256 MiB memory limit). The export bytes of a realm do not tell its heap: the
// importer decodes objects as checks use them, so a realm grows with use
// (on a large module, to about twice its export bytes). A var for tests.
var sharedHeapBudget uint64 = 192 << 20

// liveHeap reads the live heap after the last GC (0 if the runtime does
// not report it).
var liveHeap = func() uint64 {
	// A runtime without the first metric (marmot's) has the second: the
	// heap objects, garbage not yet swept included.
	s := []metrics.Sample{{Name: "/gc/heap/live:bytes"}, {Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(s)
	for _, v := range s {
		if v.Value.Kind() == metrics.KindUint64 && v.Value.Uint64() > 0 {
			return v.Value.Uint64()
		}
	}
	return 0
}

// trimRealmsByHeap drops the least recently used realms other than keep
// while the live heap is over sharedHeapBudget: as many as cover the
// excess, each counted at its share of the heap (its export bytes times
// the live heap over the export bytes of all realms, as if the realms held
// all of it). It reports the number of realms dropped. The caller holds
// sh.mu.
func (sh *Shared) trimRealmsByHeap(keep string, live uint64) int {
	if live <= sharedHeapBudget {
		return 0
	}
	var total int64
	keys := make([]string, 0, len(sh.realms))
	for k, r := range sh.realms {
		total += r.exportBytes.Load()
		if k != keep {
			keys = append(keys, k)
		}
	}
	if total <= 0 {
		return 0
	}
	slices.SortFunc(keys, func(a, b string) int { return cmp.Compare(sh.realms[a].used.Load(), sh.realms[b].used.Load()) })
	excess := float64(live - sharedHeapBudget)
	perByte := float64(live) / float64(total)
	n := 0
	for _, k := range keys {
		if excess <= 0 {
			break
		}
		excess -= float64(sh.realms[k].exportBytes.Load()) * perByte
		delete(sh.realms, k)
		n++
	}
	return n
}

// trimRealms drops the least recently used realms other than keep while the
// export data of all of them is above sharedRealmBytes, and then while the
// live heap is over sharedHeapBudget. A session that had a dropped realm
// gets a new one when it next asks. The caller holds sh.mu.
func (sh *Shared) trimRealms(keep string) {
	defer func() { sh.trimRealmsByHeap(keep, sh.heapNow()) }()
	var total int64
	keys := make([]string, 0, len(sh.realms))
	for k, r := range sh.realms {
		total += r.exportBytes.Load()
		if k != keep {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b string) int { return cmp.Compare(sh.realms[a].used.Load(), sh.realms[b].used.Load()) })
	for _, k := range keys {
		if total <= sharedRealmBytes {
			break
		}
		total -= sh.realms[k].exportBytes.Load()
		delete(sh.realms, k)
	}
}

// dropIdleRealms drops the realms that no session asked for in idle; it
// reports whether it dropped any.
func (sh *Shared) dropIdleRealms(idle time.Duration) bool {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	n := len(sh.realms)
	maps.DeleteFunc(sh.realms, func(_ string, r *realm) bool { return time.Since(time.Unix(0, r.used.Load())) > idle })
	// The realm used last stays; the others go while the heap is over the
	// budget.
	last := ""
	for k, r := range sh.realms {
		if last == "" || r.used.Load() > sh.realms[last].used.Load() {
			last = k
		}
	}
	sh.trimRealmsByHeap(last, sh.heapNow())
	return len(sh.realms) < n
}

// realmsOf returns the shared realms of a workspace root and environment.
func (sh *Shared) realmsOf(root, env string) []*realm {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	var out []*realm
	for k, r := range sh.realms {
		if r.root == root && strings.HasPrefix(k, env+"\x00") && !r.isStale() {
			out = append(out, r)
		}
	}
	return out
}

// seedRealm gives a new shared realm the export listing saved in the
// manifest of the session's root, and saves what go list adds later.
func (s *server) seedRealm(r *realm) {
	if s.wsRoot == "" {
		return
	}
	root := s.cfg.Shared.rootOf(s.cfg.Env, s.wsRoot)
	si := s.index()
	env := envKey(s.cfg.Env)
	k := root + "\x00" + env
	// The graph and manifest of root at the time of the call; nil, nil
	// while there is none.
	current := func() (*graph, *manifest) {
		si.mu.Lock()
		defer si.mu.Unlock()
		if e := si.graphs[k]; e != nil && !e.stale && e.man != nil {
			return e.g, e.man
		}
		return nil, nil
	}
	// Keys of the files on disk: the shared realm lists without overlay.
	disk := func(g *graph) *keys { return &keys{g: g, h: si.hasher, env: env, memo: map[string]string{}} }
	if s.cheapGraph(root, nil) != nil {
		if g, m := current(); m != nil {
			maps.Copy(r.exports, m.seedExports(g, disk(g)))
		}
	}
	r.listed = func(ls map[string]listed) {
		if g, m := current(); m != nil && m.recordExports(g, disk(g), ls) {
			m.saveLater()
		}
	}
}

// overlayFile writes a go command overlay of the unsaved documents for
// commands that must see them (the workspace graph), or returns "".
func (s *server) overlayFile() string {
	dirty := s.dirtyDocs()
	if len(dirty) == 0 {
		return ""
	}
	dir, err := os.MkdirTemp(s.tmp, "ov")
	if err != nil {
		return ""
	}
	ov, err := writeOverlay(dir, dirty)
	if err != nil {
		s.cfg.Log("overlay: %v", err)
		return ""
	}
	return ov
}

func (s *server) metaFor(path string) (*pkgMeta, error) {
	return s.metaAt(path, false)
}

// metaAt is metaFor; for background work (bg) it returns errPaused in
// place of a go list while the daemon is paused.
func (s *server) metaAt(path string, bg bool) (*pkgMeta, error) {
	return s.metaAtCtx(s.goCtx(bg), path, bg)
}

// metaAtCtx is metaAt with ctx for any go command it starts.
func (s *server) metaAtCtx(ctx context.Context, path string, bg bool) (*pkgMeta, error) {
	if m := s.metas[path]; m != nil {
		return m, nil
	}
	var m *pkgMeta
	if s.cfg.Shared != nil {
		// From the workspace graph when it costs no go list.
		root := s.roots[path]
		if root == "" {
			// For background work the gate looks at the pause when the go
			// env starts: after a wait for the cache of roots too.
			var err error
			if root, err = s.cfg.Shared.rootOfCtx(ctx, s.cfg.Env, dirOf(path)); err != nil {
				return nil, err
			}
		}
		if m = metaFromGraph(s.cheapGraph(root, s.dirtyDocs()), path); m != nil {
			s.roots[path] = root
		}
	}
	if m == nil {
		var err error
		ov := ""
		if _, err := os.Stat(path); err != nil {
			ov = s.overlayFile() // a new file that is not saved yet
		}
		if !inModule(s.cfg.Env, dirOf(path)) {
			return nil, errNoModule
		}
		if ctx.Err() != nil {
			return nil, errStopped
		}
		if bg && s.noBackground() {
			return nil, errPaused
		}
		if m, err = pkgForCtx(ctx, s.cfg.Env, path, ov); err != nil {
			return nil, err
		}
	}
	if p := splitPrograms(m, path, s.source); p != nil {
		m = p
	}
	for _, f := range m.Files {
		if strings.HasSuffix(f, "_test.go") == strings.HasSuffix(path, "_test.go") || !strings.HasSuffix(f, "_test.go") {
			if s.metas[f] == nil || f == path {
				s.metas[f] = m
			}
		}
	}
	s.metas[path] = m
	return m, nil
}

// checkedFor returns the package of path checked with bodies in its open
// files and in path.
func (s *server) checkedFor(path string) (*checked, error) {
	return s.checkedAt(path, false)
}

// checkedAt is checkedFor; for a background check (bg) it returns
// errPaused when the daemon paused while it ran go list or waited for the
// realm. It holds the session lock throughout: background work plans
// under it and checks without it (planCheck, runCheck, storeCheck).
func (s *server) checkedAt(path string, bg bool) (*checked, error) {
	j, err := s.planCheck(path, bg)
	if err != nil || j.c != nil {
		return j.cOrNil(), err
	}
	c, err := s.runCheck(j, bg)
	if err != nil {
		return nil, err
	}
	s.storeCheck(j, c)
	return c, nil
}

// checkJob is a check of a package planned under the session lock: the
// meta, the realm and the documents are those of the plan, so it runs
// without the session lock and checks what its share was taken for.
type checkJob struct {
	meta      *pkgMeta
	r         *realm
	bodies    map[string]bool
	key, skey string
	ckey      []byte // the hash of the content, without the realm (the log)
	caller    string // what asked for the check (the log)
	src       sourceFunc
	c         *checked // a kept check: nothing to run
	// docs are the open documents of the package at the plan, and their
	// versions: an edit while the check runs makes it old (current).
	docs map[string]docAt
}

type docAt struct {
	d   *doc
	ver int
}

// docsOf returns the open documents of meta's files and their versions.
// The caller holds s.mu.
func (s *server) docsOf(meta *pkgMeta) map[string]docAt {
	docs := map[string]docAt{}
	for _, f := range meta.Files {
		if d := s.docs[f]; d != nil {
			docs[f] = docAt{d, d.version}
		}
	}
	return docs
}

// current reports whether the open documents of the package are those
// that the planned check read, also for a check found kept: it matched
// the texts of the plan. The caller holds s.mu.
func (j *checkJob) current(s *server) bool {
	return s.docsSame(j.meta, j.docs)
}

// docsSame reports whether the open documents of meta's files are docs
// (docsOf): none opened, closed or edited since. The caller holds s.mu.
func (s *server) docsSame(meta *pkgMeta, docs map[string]docAt) bool {
	for _, f := range meta.Files {
		d, at := s.docs[f], docs[f]
		if d != at.d || d != nil && d.version != at.ver {
			return false
		}
	}
	return true
}

func (j *checkJob) cOrNil() *checked {
	if j == nil {
		return nil
	}
	return j.c
}

// planCheck plans the check of the package of path with bodies in its open
// files and in path, or finds it kept. The caller holds the session lock.
func (s *server) planCheck(path string, bg bool) (*checkJob, error) {
	meta, err := s.metaAt(path, bg)
	if err != nil {
		return nil, err
	}
	if bg && s.noBackground() {
		return nil, errPaused
	}
	bodies := map[string]bool{path: true}
	for _, f := range meta.Files {
		if s.docs[f] != nil {
			bodies[f] = true
		}
	}
	key := meta.ID + "|" + strings.Join(slices.Sorted(maps.Keys(bodies)), ",")
	r, err := s.getRealmCtx(s.goCtx(bg))
	if err != nil {
		return nil, err
	}
	// Entries of an older realm are not asked for again.
	s.cache = slices.DeleteFunc(s.cache, func(e sessionCheck) bool { return e.realm != r })
	for i, e := range s.cache {
		if e.key == key && e.meta == meta {
			if c := s.cfg.Shared.check(e.skey); c != nil {
				s.cache = slices.Insert(slices.Delete(s.cache, i, i+1), 0, e)
				return &checkJob{meta: meta, c: c, docs: s.docsOf(meta)}, nil
			}
			s.cache = slices.Delete(s.cache, i, i+1)
			break
		}
	}
	// Sessions that check the same files against the same realm share the
	// result.
	// ckey is the hash of the checked bodies alone (not the closed files or
	// the deps); the log shows it next to the cache key, so that a check of
	// the same bodies against a newer realm shows as one.
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00", key, strings.Join(meta.Files, "\x00"))
	for _, f := range slices.Sorted(maps.Keys(bodies)) {
		text, _ := s.source(f)
		fmt.Fprintf(h, "%d\x00", len(text))
		h.Write(text)
	}
	ckey := h.Sum(nil)
	sk := sha256.Sum256(fmt.Appendf(ckey[:len(ckey):len(ckey)], "\x00%p", r))
	j := &checkJob{meta: meta, r: r, bodies: bodies, key: key, skey: string(sk[:]), ckey: ckey, caller: checkCaller(), docs: s.docsOf(meta)}
	if c := s.cfg.Shared.check(j.skey); c != nil {
		j.c = c
		s.storeCheck(j, c)
		return j, nil
	}
	snap := make(map[string][]byte, len(s.docs))
	for p, d := range s.docs {
		snap[p] = d.text
	}
	j.src = func(p string) ([]byte, bool) {
		if t, ok := snap[p]; ok {
			return t, true
		}
		b, err := os.ReadFile(p)
		return b, err == nil
	}
	return j, nil
}

// onPlanned, when set (tests), is called when a diagnosis has planned
// its check of path and let the session lock go.
var onPlanned atomic.Pointer[func(path string)]

// checkFlight is a planned check that runs now. Work of any session that
// needs the same check (checkJob.skey) waits for it.
type checkFlight struct {
	s    *server // the session that runs it
	done chan struct{}
	c    *checked // set before done closes; nil: nothing was kept
}

// claimCheck returns the flight of the check skey, and whether the caller
// is the one that runs it: then it must call endCheck.
func (sh *Shared) claimCheck(s *server, skey string) (*checkFlight, bool) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if f := sh.flights[skey]; f != nil {
		return f, false
	}
	if sh.flights == nil {
		sh.flights = map[string]*checkFlight{}
	}
	f := &checkFlight{s: s, done: make(chan struct{})}
	sh.flights[skey] = f
	return f, true
}

// endCheck ends the flight f of skey with its result, or nil.
func (sh *Shared) endCheck(skey string, f *checkFlight, c *checked) {
	sh.mu.Lock()
	delete(sh.flights, skey)
	sh.mu.Unlock()
	f.c = c
	close(f.done)
}

// runCheck runs a planned check, or waits for the same check in flight. It
// needs no session lock. A background check (bg) returns errPaused when
// the daemon paused while it waited for the realm.
//
// Background checks run without the session lock, so a request can come
// while the check that it needs runs. Before it waited here, it ran the
// same go list and type check a second time.
func (s *server) runCheck(j *checkJob, bg bool) (*checked, error) {
	for {
		f, mine := s.cfg.Shared.claimCheck(s, j.skey)
		if mine {
			return s.flyCheck(j, bg, f)
		}
		if err := s.waitCheck(j, f); err != nil {
			return nil, err
		}
		if f.c != nil {
			return f.c, nil
		}
		// The other one kept nothing (a pause, the end of its session, a
		// panic): this work runs the check itself.
	}
}

// waitCheck waits for the end of the flight f, or of the session. The
// session that runs f shows its progress; another one shows its own.
func (s *server) waitCheck(j *checkJob, f *checkFlight) error {
	if f.s != s {
		defer s.progress("Loading "+j.meta.Path, "go list and type check")()
	}
	select {
	case <-f.done:
		return nil
	case <-s.bgCtx().Done():
		return errPaused
	}
}

// flyCheck runs the planned check j as the flight f.
func (s *server) flyCheck(j *checkJob, bg bool, f *checkFlight) (kept *checked, err error) {
	defer func() { s.cfg.Shared.endCheck(j.skey, f, kept) }() // also after a panic
	// A flight that ended between the plan and the claim kept its result.
	if c := s.cfg.Shared.check(j.skey); c != nil {
		return c, nil
	}
	end := s.progress("Loading "+j.meta.Path, "go list and type check")
	defer end()
	c := func() *checked {
		j.r.mu.Lock()
		defer j.r.mu.Unlock() // also after a panic in the check
		if bg && s.noBackground() {
			return nil
		}
		return checkCtx(s.goCtx(bg), j.r, j.meta, j.src, j.bodies, false)
	}()
	if c == nil {
		return nil, errPaused
	}
	c.realm = j.r
	if c.paused || bg && s.noBackground() {
		// A pause came in the check: a listing it needed did not run, so
		// its errors may be wrong. It is not kept.
		return nil, errPaused
	}
	if tm := c.timing; tm.parse+tm.list+tm.check > 50*time.Millisecond {
		s.cfg.Log("check %s (%d files) key %x bodies %x realm %s for %s in %s: parse %v, go list %v, type check %v",
			j.meta.ID, len(j.meta.Files), []byte(j.skey)[:6], j.ckey[:6], j.r.id(), j.caller, filepath.Base(s.wsRoot), tm.parse, tm.list, tm.check)
	}
	c.key = j.key
	// One slot per session and package: a check against a newer edit, or
	// with another file open, replaces the older one. Other sessions still
	// find it by skey while it stays.
	s.cfg.Shared.keep(j.skey, fmt.Sprintf("%p\x00%s", s, j.meta.ID), c)
	return c, nil
}

// storeCheck records a check in the session's list of recent checks. The
// caller holds the session lock.
func (s *server) storeCheck(j *checkJob, c *checked) {
	if j.r == nil {
		return // found in the list
	}
	s.cache = slices.Insert(s.cache, 0, sessionCheck{j.key, j.meta, j.r, j.skey})
	if len(s.cache) > maxChecked {
		s.cache = s.cache[:maxChecked]
	}
}

// runBg runs a planned background check in its share of the daemon. ok is
// false when the session ended or the daemon paused before it ran. The
// caller holds no session lock.
func (s *server) runBg(j *checkJob) (*checked, bool) {
	if j.c != nil {
		return j.c, true
	}
	release, ok := s.cfg.Shared.admitBg(s.bgCtx(), checkWeight(j.meta))
	if !ok {
		return nil, false
	}
	defer release()
	c, err := s.runCheck(j, true)
	return c, err == nil
}

// schedule diagnoses the package of path after delay; withWorker also
// runs the whole-package check.
func (s *server) schedule(path string, delay time.Duration, withWorker bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.timers[path]; t != nil {
		t.Stop()
	}
	s.timers[path] = time.AfterFunc(delay, func() {
		defer s.guard("diagnose " + path)
		s.diagnoseMerged(path, withWorker)
	})
}

// diagRun is a diagnose run in flight: again asks for one more run when it
// ends, worker for that run to include the worker.
type diagRun struct{ again, worker bool }

// diagnoseMerged runs diagnose unless a run for path is in flight; then it
// asks that run for one more. A check of a large package can take minutes,
// and without this every edit and save in that time queued its own run
// behind the session lock.
func (s *server) diagnoseMerged(path string, withWorker bool) {
	s.mu.Lock()
	if b := s.diagBusy[path]; b != nil {
		b.again, b.worker = true, b.worker || withWorker
		s.mu.Unlock()
		return
	}
	b := &diagRun{}
	s.diagBusy[path] = b
	s.mu.Unlock()
	done := false
	defer func() {
		if !done { // a panic: let later runs start
			s.mu.Lock()
			delete(s.diagBusy, path)
			s.mu.Unlock()
		}
	}()
	for {
		s.diagnose(path, withWorker)
		s.mu.Lock()
		if !b.again {
			delete(s.diagBusy, path)
			done = true
			s.mu.Unlock()
			return
		}
		withWorker, b.again, b.worker = b.worker, false, false
		s.mu.Unlock()
	}
}

// scheduleWorker runs the whole-package check of path's package after delay.
func (s *server) scheduleWorker(path string, delay time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := "w\x00" + path
	if t := s.timers[k]; t != nil {
		t.Stop()
	}
	s.timers[k] = time.AfterFunc(delay, func() {
		defer s.guard("worker check of " + path)
		s.diagnoseMerged(path, true)
	})
}

func (s *server) importerDelay() time.Duration {
	if f := s.cfg.importerAfter; f != nil {
		return f()
	}
	return importerQuiet
}

func (s *server) cancelImportersLocked() {
	if t := s.timers["imp\x00"]; t != nil {
		t.Stop()
		delete(s.timers, "imp\x00")
	}
	if s.impCancel != nil {
		s.impCancel()
		s.impCancel = nil
		s.impCtx = nil
	}
}

func snapSource(snap map[string][]byte) sourceFunc {
	return func(p string) ([]byte, bool) {
		if t, ok := snap[p]; ok {
			return t, true
		}
		b, err := os.ReadFile(p)
		return b, err == nil
	}
}

// scheduleImporters runs pending closed-importer checks after delay if no
// new edit arrives in this session.
func (s *server) scheduleImporters(gen uint64, delay time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.editGen != gen {
		return
	}
	const key = "imp\x00"
	if t := s.timers[key]; t != nil {
		t.Stop()
	}
	s.timers[key] = time.AfterFunc(delay, func() {
		defer s.guard("importers")
		s.runPendingImporters(gen)
	})
}

func (s *server) runPendingImporters(gen uint64) {
	if s.noBackground() {
		return
	}
	s.mu.Lock()
	if s.noBackground() || s.editGen != gen || len(s.impQueue) == 0 {
		s.mu.Unlock()
		return
	}
	if s.impCancel == nil {
		s.impCtx, s.impCancel = context.WithCancel(s.bgCtx())
	}
	impCtx := s.impCtx
	pending := maps.Clone(s.impQueue)
	s.mu.Unlock()

	release, ok := s.cfg.Shared.admitImporter(impCtx)
	if !ok {
		return
	}
	defer release()

	more := false
	for _, p := range slices.Sorted(maps.Keys(pending)) {
		if impCtx.Err() != nil || s.noBackground() {
			return
		}
		saved := pending[p]
		s.mu.Lock()
		if s.editGen != gen {
			s.mu.Unlock()
			return
		}
		if cur, ok := s.impQueue[p]; ok && cur {
			saved = true
		}
		s.mu.Unlock()
		switch s.diagnoseImporters(impCtx, p, saved) {
		case impDone:
			if impCtx.Err() == nil {
				s.mu.Lock()
				if s.editGen == gen {
					if cur, ok := s.impQueue[p]; ok && (!cur || saved) {
						delete(s.impQueue, p)
					}
				}
				s.mu.Unlock()
			}
		case impMore:
			more = true
		}
	}
	if more && impCtx.Err() == nil && !s.noBackground() {
		s.scheduleImporters(gen, s.importerDelay())
	}
}

const msgNoModule = "This file is outside a Go module. No go.mod is in its directory or above it, so goplz does not check the file. To check it, run go mod init at the root of the module."

func (s *server) diagnose(path string, withWorker bool) {
	if s.noBackground() {
		return
	}
	s.mu.Lock()
	if s.noBackground() {
		s.mu.Unlock()
		return
	}
	meta, err := s.metaAt(path, true)
	if errors.Is(err, errPaused) {
		s.mu.Unlock()
		return
	}
	if errors.Is(err, errNoModule) {
		// One diagnostic that says why, and no go list per edit.
		var text []byte
		if d := s.docs[path]; d != nil {
			text = d.text
		}
		s.shown[path] = true
		s.publish(path, text, []diag{{File: path, Msg: msgNoModule, Source: "goplz", Severity: 3}})
		s.mu.Unlock()
		return
	}
	if err != nil {
		s.mu.Unlock()
		s.cfg.Log("diagnose %s: %v", path, err)
		return
	}
	if s.files[meta.ID] == nil {
		s.files[meta.ID] = map[string]bool{}
	}
	for _, f := range meta.Files {
		s.files[meta.ID][f] = true
	}
	if s.noBackground() { // go list ran meanwhile
		s.mu.Unlock()
		return
	}
	var job *checkJob
	if s.anyOpen(meta) {
		if job, err = s.planCheck(firstOpen(meta, s.docs), true); errors.Is(err, errPaused) {
			s.mu.Unlock()
			return
		}
	}
	s.pgen[meta.ID]++
	gen := s.pgen[meta.ID]
	planned := s.docsOf(meta) // with no open file too: a reopen makes it old
	s.mu.Unlock()
	if f := onPlanned.Load(); f != nil {
		(*f)(path)
	}
	// The check runs in its share of the daemon, without the session lock.
	var live *checked
	if job != nil {
		var ok bool
		if live, ok = s.runBg(job); !ok {
			return
		}
	}
	s.mu.Lock()
	// Else a later diagnose publishes: one that a later plan started, or
	// the one of the edit that made the check old.
	if s.pgen[meta.ID] == gen && !s.noBackground() && s.docsSame(meta, planned) {
		if job != nil && job.c == nil {
			s.storeCheck(job, live)
		}
		if live != nil && !live.hasErr && len(live.diags) == 0 {
			if _, ok := s.lastImpAPI[meta.ID]; !ok {
				edited := false
				for _, f := range meta.Files {
					if d := s.docs[f]; d != nil && d.everDeclChanged {
						edited = true
						break
					}
				}
				if !edited {
					if h := exportedAPIHash(live.pkg); h != "" {
						s.lastImpAPI[meta.ID] = h
						s.lastFarImpAPI[meta.ID] = h
					}
				}
			}
		}
		s.publishPkg(meta, live)
	}
	s.mu.Unlock()
	if withWorker {
		s.runWorker([]*pkgMeta{meta}, nil)
	}
}

// runWorker checks packages whole in a worker process and publishes the
// results. It hands the worker the session realm's export listing and the
// unsaved documents, so the worker runs no go list for them.
// runWorker checks metas in a worker process and publishes the results;
// then, when set, runs after the results are in (or the run failed).
func (s *server) runWorker(metas []*pkgMeta, then func()) {
	// A package whose files the build excludes lists no files: there is
	// nothing for the worker to check.
	file := ""
	for _, m := range metas {
		if len(m.Files) > 0 {
			file = m.Files[0]
			break
		}
	}
	if file == "" {
		if then != nil {
			then()
		}
		return
	}
	if s.noBackground() {
		return // a resync runs it again
	}
	s.mu.Lock()
	if s.noBackground() {
		s.mu.Unlock()
		return
	}
	key := ""
	for _, m := range metas {
		key += m.ID + "\x00"
	}
	if w := s.workBusy[key]; w != nil {
		// One run of these packages at a time; the requests made while it
		// runs merge into one more run with the newest metas.
		w.again, w.metas = true, metas
		for _, m := range metas {
			s.wgen[m.ID]++ // the run in flight is old: it publishes nothing
		}
		if then != nil {
			w.then = append(w.then, then)
		}
		s.mu.Unlock()
		return
	}
	s.workBusy[key] = &workRun{}
	r, err := s.getRealmCtx(s.goCtx(true))
	if err != nil {
		delete(s.workBusy, key) // paused: the resync runs it again
		s.mu.Unlock()
		return
	}
	req := CheckRequest{File: file, Env: s.cfg.Env, Overlays: map[string]string{}, Pkgs: metas, Exports: map[string]listed{}}
	if r.base != nil {
		r.mu.Lock()
		maps.Copy(req.Exports, r.exports)
		r.mu.Unlock()
		req.Source = slices.Sorted(maps.Keys(r.fromSource))
	} else {
		r.mu.Lock()
		maps.Copy(req.Exports, r.exports)
		r.mu.Unlock()
	}
	versions := map[string]int{}
	for p, d := range s.docs {
		req.Overlays[p] = string(d.text)
		versions[p] = d.version
	}
	gens := map[string]int{}
	for _, m := range metas {
		s.wgen[m.ID]++
		gens[m.ID] = s.wgen[m.ID]
		if s.files[m.ID] == nil {
			s.files[m.ID] = map[string]bool{}
		}
		for _, f := range m.Files {
			s.files[m.ID][f] = true
		}
	}
	s.mu.Unlock()
	go func() {
		defer s.guard("worker of " + metas[0].ID)
		if then != nil {
			defer then()
		}
		defer func() {
			s.mu.Lock()
			w := s.workBusy[key]
			delete(s.workBusy, key)
			s.mu.Unlock()
			if w != nil && w.again {
				thens := w.then
				s.runWorker(w.metas, func() {
					for _, f := range thens {
						f()
					}
				})
			}
		}()
		res, ok, err := s.workerRun(req)
		if !ok {
			return
		}
		if err != nil {
			s.cfg.Log("worker %s: %v", metas[0].ID, err)
			return
		}
		s.mu.Lock()
		if s.noBackground() {
			s.mu.Unlock()
			return // the result and its live checks go: a resync makes them again
		}
		byPkg := map[string]map[string][]diag{}
		for _, d := range res.Diags {
			id := d.Pkg
			if id == "" {
				id = metas[0].ID
			}
			if byPkg[id] == nil {
				byPkg[id] = map[string][]diag{}
			}
			byPkg[id][d.File] = append(byPkg[id][d.File], d)
		}
		var lives []liveJob
		for _, m := range metas {
			if s.wgen[m.ID] != gens[m.ID] {
				continue // a later run is on its way
			}
			s.worker[m.ID] = byPkg[m.ID]
			s.wdone[m.ID] = gens[m.ID]
			wv := map[string]int{}
			for _, f := range m.Files {
				if v, ok := versions[f]; ok {
					wv[f] = v
				}
			}
			s.workerVer[m.ID] = wv
			if s.anyOpen(m) {
				j, err := s.planCheck(firstOpen(m, s.docs), true)
				if errors.Is(err, errPaused) {
					s.mu.Unlock()
					return
				}
				if err == nil {
					s.pgen[m.ID]++
					lives = append(lives, liveJob{m, j, s.pgen[m.ID]})
					continue
				}
			}
			s.publishPkg(m, nil)
		}
		s.mu.Unlock()
		// The live checks of the open packages run in their share of the
		// daemon, without the session lock; each publishes unless a later
		// run or diagnose made it old.
		for _, l := range lives {
			live, ok := s.runBg(l.job)
			if !ok {
				return
			}
			s.mu.Lock()
			if s.pgen[l.m.ID] == l.gen && s.wgen[l.m.ID] == gens[l.m.ID] && !s.noBackground() && l.job.current(s) {
				if l.job.c == nil {
					s.storeCheck(l.job, live)
				}
				s.publishPkg(l.m, live)
			}
			s.mu.Unlock()
		}
	}()
}

// liveJob is the live check of an open package after a worker run.
type liveJob struct {
	m   *pkgMeta
	job *checkJob
	gen int // pgen of the package at the plan
}

// workerRun runs req in a worker slot. ok is false when the session ended
// or the daemon paused before it ran. The slot goes back on every return,
// a panic of the worker included.
func (s *server) workerRun(req CheckRequest) (res CheckResult, ok bool, err error) {
	release, ok := s.cfg.Shared.admitWorker(s.bgCtx())
	if !ok {
		return res, false, nil
	}
	defer release()
	if s.noBackground() {
		return res, false, nil
	}
	// A check in this process (RunCheck, also when the Config names it)
	// runs its go commands through the pause gate. A worker process gets
	// no pause signal: its memory is not the daemon's.
	req.ctx = s.goCtx(true)
	run := s.cfg.Worker
	if run == nil {
		run = RunCheck
	}
	res, err = run(req)
	return res, true, err
}

// bgCtx is the context of the session's background work: it ends with the
// session.
func (s *server) bgCtx() context.Context {
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

// workRun is a worker run in flight: again asks for one more run of metas
// when it ends, and then holds the callbacks of the merged requests.
type workRun struct {
	again bool
	metas []*pkgMeta
	then  []func()
}

type preparedWorker struct {
	metas    []*pkgMeta
	req      CheckRequest
	gens     map[string]int
	versions map[string]int
}

// prepareImporterWorker snapshots the realm and overlays and bumps wgen for
// metas. The caller holds no session lock.
func (s *server) prepareImporterWorker(impCtx context.Context, metas []*pkgMeta) (*preparedWorker, bool) {
	var valid []*pkgMeta
	for _, m := range metas {
		if len(m.Files) > 0 {
			valid = append(valid, m)
		}
	}
	if len(valid) == 0 {
		return nil, false
	}
	if impCtx.Err() != nil || s.noBackground() {
		return nil, false
	}
	goCtx := pauseCtx(impCtx, s.noBackground)
	s.mu.Lock()
	defer s.mu.Unlock()
	if impCtx.Err() != nil || s.noBackground() {
		return nil, false
	}
	r, err := s.getRealmCtx(goCtx)
	if err != nil {
		return nil, false
	}
	req := CheckRequest{File: valid[0].Files[0], Env: s.cfg.Env, Overlays: map[string]string{}, Pkgs: valid, Exports: map[string]listed{}}
	if r.base != nil {
		r.mu.Lock()
		maps.Copy(req.Exports, r.exports)
		r.mu.Unlock()
		req.Source = slices.Sorted(maps.Keys(r.fromSource))
	} else {
		r.mu.Lock()
		maps.Copy(req.Exports, r.exports)
		r.mu.Unlock()
	}
	versions := make(map[string]int, len(s.docs))
	for p, d := range s.docs {
		req.Overlays[p] = string(d.text)
		versions[p] = d.version
	}
	gens := make(map[string]int, len(valid))
	for _, m := range valid {
		s.wgen[m.ID]++
		gens[m.ID] = s.wgen[m.ID]
		if s.files[m.ID] == nil {
			s.files[m.ID] = map[string]bool{}
		}
		for _, f := range m.Files {
			s.files[m.ID][f] = true
		}
	}
	return &preparedWorker{metas: valid, req: req, gens: gens, versions: versions}, true
}

// execImporterWorker runs prep in a worker slot and publishes its results.
// Cancelling impCtx aborts the wait, kills a running worker process, and
// drops its results.
func (s *server) execImporterWorker(impCtx context.Context, prep *preparedWorker, ownerPkgID string, isFar bool) bool {
	release, ok := s.cfg.Shared.admitWorker(impCtx)
	if !ok {
		return false
	}
	defer release()
	if impCtx.Err() != nil || s.noBackground() {
		return false
	}
	req := prep.req
	req.ctx = pauseCtx(impCtx, s.noBackground)
	run := s.cfg.Worker
	if run == nil {
		run = RunCheck
	}
	res, err := run(req)
	if impCtx.Err() != nil || s.noBackground() {
		return false
	}
	if err != nil {
		s.cfg.Log("worker %s: %v", prep.metas[0].ID, err)
		return false
	}
	s.mu.Lock()
	if impCtx.Err() != nil || s.noBackground() {
		s.mu.Unlock()
		return false
	}
	byPkg := map[string]map[string][]diag{}
	for _, d := range res.Diags {
		id := d.Pkg
		if id == "" {
			id = prep.metas[0].ID
		}
		if byPkg[id] == nil {
			byPkg[id] = map[string][]diag{}
		}
		byPkg[id][d.File] = append(byPkg[id][d.File], d)
	}
	if isFar {
		s.lastFarImpAPI[ownerPkgID] = ""
	} else {
		s.lastImpAPI[ownerPkgID] = ""
	}
	var lives []liveJob
	for _, m := range prep.metas {
		if s.wgen[m.ID] != prep.gens[m.ID] {
			continue
		}
		s.worker[m.ID] = byPkg[m.ID]
		s.wdone[m.ID] = prep.gens[m.ID]
		wv := map[string]int{}
		for _, f := range m.Files {
			if v, ok := prep.versions[f]; ok {
				wv[f] = v
			}
		}
		s.workerVer[m.ID] = wv
		if s.anyOpen(m) {
			j, err := s.planCheck(firstOpen(m, s.docs), true)
			if errors.Is(err, errPaused) {
				s.mu.Unlock()
				return false
			}
			if err == nil {
				s.pgen[m.ID]++
				lives = append(lives, liveJob{m, j, s.pgen[m.ID]})
				continue
			}
		}
		s.publishPkg(m, nil)
	}
	s.mu.Unlock()
	for _, l := range lives {
		if impCtx.Err() != nil || s.noBackground() {
			return false
		}
		live, ok := s.runBg(l.job)
		if !ok || impCtx.Err() != nil {
			return false
		}
		s.mu.Lock()
		if impCtx.Err() == nil && s.pgen[l.m.ID] == l.gen && s.wgen[l.m.ID] == prep.gens[l.m.ID] && !s.noBackground() && l.job.current(s) {
			if l.job.c == nil {
				s.storeCheck(l.job, live)
			}
			s.publishPkg(l.m, live)
		}
		s.mu.Unlock()
	}
	return impCtx.Err() == nil && !s.noBackground()
}

// currentAPIHash returns the exported API hash of meta's current type-checked
// package, reusing the daemon's cached check when an open file is present.
// Returns "", true when the package has syntax or type errors (forcing an
// importer check), and "", false when cancelled or paused.
func (s *server) currentAPIHash(impCtx context.Context, meta *pkgMeta, curSnap map[string][]byte) (string, bool) {
	if impCtx.Err() != nil || s.noBackground() {
		return "", false
	}
	goCtx := pauseCtx(impCtx, s.noBackground)
	s.mu.Lock()
	if impCtx.Err() != nil || s.noBackground() {
		s.mu.Unlock()
		return "", false
	}
	if open := firstOpen(meta, s.docs); open != "" {
		j, err := s.planCheck(open, true)
		s.mu.Unlock()
		if err != nil {
			return "", false
		}
		c := j.c
		if c == nil {
			release, ok := s.cfg.Shared.admitBg(impCtx, checkWeight(j.meta))
			if !ok {
				return "", false
			}
			c, err = s.runCheck(j, true)
			release()
			if err != nil || impCtx.Err() != nil {
				return "", false
			}
			s.mu.Lock()
			if impCtx.Err() == nil && !s.noBackground() && j.current(s) {
				s.storeCheck(j, c)
			}
			s.mu.Unlock()
		}
		if c == nil || c.paused {
			return "", false
		}
		if c.hasErr || len(c.diags) > 0 {
			return "", true
		}
		return exportedAPIHash(c.pkg), true
	}
	r, err := s.getRealmCtx(goCtx)
	s.mu.Unlock()
	if err != nil {
		return "", false
	}
	return s.declsAPIHash(impCtx, r, meta, curSnap)
}

// baselineAPIHash returns the exported API hash of meta from its pre-edit
// baseline texts against the base realm.
func (s *server) baselineAPIHash(impCtx context.Context, meta *pkgMeta, baseSnap map[string][]byte) (string, bool) {
	if impCtx.Err() != nil || s.noBackground() {
		return "", false
	}
	base, err := s.baseRealm(pauseCtx(impCtx, s.noBackground))
	if err != nil {
		return "", false
	}
	return s.declsAPIHash(impCtx, base, meta, baseSnap)
}

func (s *server) declsAPIHash(impCtx context.Context, r *realm, meta *pkgMeta, snap map[string][]byte) (string, bool) {
	release, ok := s.cfg.Shared.admitBg(impCtx, checkWeight(meta))
	if !ok {
		return "", false
	}
	defer release()
	goCtx := pauseCtx(impCtx, s.noBackground)
	r.mu.Lock()
	defer r.mu.Unlock()
	if impCtx.Err() != nil || s.noBackground() {
		return "", false
	}
	c := checkCtx(goCtx, r, meta, snapSource(snap), nil, false)
	if c == nil || c.paused {
		return "", false
	}
	if c.hasErr || len(c.diags) > 0 {
		return "", true
	}
	return exportedAPIHash(c.pkg), true
}

// onImporterDone, when set (tests), is called when diagnoseImporters
// finishes for path; ran is true when it checked importers, false when
// skipped because the exported API did not change.
var onImporterDone atomic.Pointer[func(path string, ran bool)]

type impOutcome int

const (
	impAborted impOutcome = iota // cancelled, paused, or failed: keep in impQueue
	impDone                      // finished all batches: remove from impQueue
	impMore                      // batch finished, more named direct importers remain
)

// diagnoseImporters checks closed workspace packages that import the package
// of path, skipping when its exported API did not change since the last
// check. Error-showing importers go first outside the caps; every direct
// importer naming a changed declaration is checked in batches of
// maxDirectImporters with importerDelay between batches (setting lastImpAPI
// only when the last batch finishes); direct importers naming nothing that
// changed stay capped at maxDirectImporters; far importers run only after a
// save, capped at maxFarImporters.
func (s *server) diagnoseImporters(impCtx context.Context, path string, saved bool) impOutcome {
	if impCtx.Err() != nil || s.noBackground() {
		return impAborted
	}
	goCtx := pauseCtx(impCtx, s.noBackground)
	s.mu.Lock()
	if impCtx.Err() != nil || s.noBackground() {
		s.mu.Unlock()
		return impAborted
	}
	meta, err := s.metaAtCtx(goCtx, path, true)
	if err != nil {
		s.mu.Unlock()
		return impAborted
	}
	if s.impForce[path] {
		s.lastImpAPI[meta.ID] = ""
		s.lastFarImpAPI[meta.ID] = ""
		delete(s.impForce, path)
	}
	lastDirect, hasBase := s.lastImpAPI[meta.ID]
	lastFar := s.lastFarImpAPI[meta.ID]
	curSnap := make(map[string][]byte, len(meta.Files))
	checkedSnap := make(map[string][]byte, len(meta.Files))
	var baseSnap map[string][]byte
	if !hasBase {
		baseSnap = make(map[string][]byte, len(meta.Files))
	}
	for _, f := range meta.Files {
		if d := s.docs[f]; d != nil {
			curSnap[f] = d.text
			checkedSnap[f] = d.impCheckedText
			if !hasBase {
				baseSnap[f] = d.impBaseline
			}
		}
	}
	root := s.roots[path]
	s.mu.Unlock()

	if !hasBase {
		base, ok := s.baselineAPIHash(impCtx, meta, baseSnap)
		if !ok {
			return impAborted
		}
		s.mu.Lock()
		if existing, ok := s.lastImpAPI[meta.ID]; ok {
			lastDirect = existing
			lastFar = s.lastFarImpAPI[meta.ID]
		} else {
			s.lastImpAPI[meta.ID] = base
			s.lastFarImpAPI[meta.ID] = base
			lastDirect, lastFar = base, base
		}
		s.mu.Unlock()
	}
	curAPI, ok := s.currentAPIHash(impCtx, meta, curSnap)
	if !ok {
		return impAborted
	}
	needDirect := curAPI == "" || curAPI != lastDirect
	needFar := saved && (curAPI == "" || curAPI != lastFar)
	if !needDirect && !needFar {
		if f := onImporterDone.Load(); f != nil {
			(*f)(path, false)
		}
		return impDone
	}

	var names []string
	if needDirect {
		for _, f := range meta.Files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			cur, ok1 := curSnap[f]
			old, ok2 := checkedSnap[f]
			if ok1 && ok2 {
				for _, n := range changedDecls(f, old, cur) {
					if !slices.Contains(names, n) {
						names = append(names, n)
					}
				}
			}
		}
	}

	if root == "" {
		var err error
		if root, err = s.cfg.Shared.rootOfCtx(goCtx, s.cfg.Env, dirOf(path)); err != nil {
			return impAborted
		}
	}
	g, err := s.graphAtCtx(goCtx, root, "", nil, true)
	if errors.Is(err, errPaused) || impCtx.Err() != nil {
		return impAborted
	}
	if err != nil {
		s.cfg.Log("importers of %s: %v", path, err)
		return impAborted
	}
	if s.noBackground() {
		return impAborted
	}

	seen := map[string]bool{meta.ID: true}
	direct := map[string]bool{}
	var queue []string
	for _, id := range g.byPath[meta.Path] {
		seen[id] = true
		rdeps := slices.Clone(g.rdeps[id])
		slices.Sort(rdeps)
		for _, r := range rdeps {
			if seen[r] {
				continue
			}
			seen[r] = true
			direct[r] = true
			queue = append(queue, r)
		}
	}
	var nearShown, nearClean, farShown, farClean []*pkgMeta
	s.mu.Lock()
	doneDirect := maps.Clone(s.impCheckedDirect[meta.ID])
	allOpen := func(m *pkgMeta) bool {
		return len(m.Files) > 0 && !slices.ContainsFunc(m.Files, func(f string) bool { return s.docs[f] == nil })
	}
	hasShown := func(m *pkgMeta) bool {
		return slices.ContainsFunc(m.Files, func(f string) bool { return s.shown[f] })
	}
	for head := 0; head < len(queue); head++ {
		id := queue[head]
		if w := g.pkgs[id]; w != nil && w.main && !allOpen(w.meta) {
			if direct[id] {
				if doneDirect[w.meta.ID] {
					// Already checked in an earlier batch for this edit.
				} else if hasShown(w.meta) {
					nearShown = append(nearShown, w.meta)
				} else {
					nearClean = append(nearClean, w.meta)
				}
			} else {
				if hasShown(w.meta) {
					farShown = append(farShown, w.meta)
				} else {
					farClean = append(farClean, w.meta)
				}
			}
		}
		rdeps := slices.Clone(g.rdeps[id])
		slices.Sort(rdeps)
		for _, r := range rdeps {
			if seen[r] {
				continue
			}
			seen[r] = true
			queue = append(queue, r)
		}
	}
	s.mu.Unlock()

	if needDirect {
		slices.SortFunc(nearShown, func(a, b *pkgMeta) int { return cmp.Compare(a.ID, b.ID) })
		nearShown = byMentions(nearShown, meta.Name, names)
		slices.SortFunc(nearClean, func(a, b *pkgMeta) int { return cmp.Compare(a.ID, b.ID) })
		nearNamed, nearOther := splitByMentions(nearClean, meta.Name, names)
		moreDirect := len(nearNamed) > maxDirectImporters
		var batchClean []*pkgMeta
		skippedDirect := 0
		if moreDirect {
			batchClean = nearNamed[:maxDirectImporters]
		} else {
			batchClean = nearNamed
			room := maxDirectImporters - len(batchClean)
			if len(nearOther) > room {
				skippedDirect = len(nearOther) - room
				nearOther = nearOther[:room]
			}
			batchClean = append(batchClean, nearOther...)
		}
		near := append(nearShown, batchClean...)
		if len(near) > 0 {
			s.cfg.Log("checking %d direct importers of %s", len(near), meta.Path)
			prep, ok := s.prepareImporterWorker(impCtx, near)
			if !ok {
				return impAborted
			}
			workerDone := make(chan struct{})
			nearOK := false
			go func() {
				defer close(workerDone)
				defer s.guard("importer worker of " + near[0].ID)
				nearOK = s.execImporterWorker(impCtx, prep, meta.ID, false)
			}()
			// The type errors of the closed direct importers come from the
			// daemon first: the worker is a new process that loads every
			// export file before it checks. Its results, with the analyzers,
			// replace these.
			n := 0
			for _, m := range near {
				if n == quickImporters || impCtx.Err() != nil {
					break
				}
				n++
				s.mu.Lock()
				if impCtx.Err() != nil || s.noBackground() {
					s.mu.Unlock()
					break
				}
				if s.anyOpen(m) {
					s.mu.Unlock()
					continue // open importers have their live check
				}
				gen := s.wgen[m.ID]
				r, err := s.getRealmCtx(goCtx)
				if err != nil {
					s.mu.Unlock()
					break
				}
				docs := make(map[string][]byte, len(s.docs))
				for p, d := range s.docs {
					docs[p] = d.text
				}
				s.mu.Unlock()
				release, ok := s.cfg.Shared.admitBg(impCtx, checkWeight(m))
				if !ok {
					break
				}
				t0 := time.Now()
				c, ok := func() (*checked, bool) {
					defer release()
					r.mu.Lock()
					defer r.mu.Unlock()
					if impCtx.Err() != nil || s.noBackground() {
						return nil, false
					}
					c := checkCtx(goCtx, r, m, func(p string) ([]byte, bool) {
						if t, ok := docs[p]; ok {
							return t, true
						}
						b, err := os.ReadFile(p)
						return b, err == nil
					}, nil, true)
					if c.paused {
						return nil, false
					}
					return c, true
				}()
				if !ok {
					break
				}
				tm := c.timing
				s.cfg.Log("importer %s in %v: parse %v, go list %v, type check %v, %d errors", m.ID, time.Since(t0), tm.parse, tm.list, tm.check, len(c.diags))
				s.mu.Lock()
				if impCtx.Err() == nil && !s.noBackground() && s.wgen[m.ID] == gen && s.wdone[m.ID] != gen {
					s.lastImpAPI[meta.ID] = ""
					byFile := map[string][]diag{}
					for _, f := range m.Files {
						byFile[f] = append(byFile[f], c.diags[f]...)
						for _, d := range s.worker[m.ID][f] {
							if d.Severity != 0 {
								byFile[f] = append(byFile[f], d) // analyzers: the file did not change
							}
						}
					}
					s.worker[m.ID] = byFile
					s.publishPkg(m, nil)
				}
				s.mu.Unlock()
			}
			<-workerDone
			if impCtx.Err() != nil || s.noBackground() || !nearOK {
				return impAborted
			}
		}
		if moreDirect {
			s.mu.Lock()
			if impCtx.Err() != nil || s.noBackground() {
				s.mu.Unlock()
				return impAborted
			}
			if s.impCheckedDirect[meta.ID] == nil {
				s.impCheckedDirect[meta.ID] = map[string]bool{}
			}
			for _, m := range near {
				s.impCheckedDirect[meta.ID][m.ID] = true
			}
			s.mu.Unlock()
			return impMore
		}
		if skippedDirect > 0 {
			s.cfg.Log("skipped %d direct importers of %s", skippedDirect, meta.Path)
		}
		s.mu.Lock()
		if impCtx.Err() != nil || s.noBackground() {
			s.mu.Unlock()
			return impAborted
		}
		delete(s.impCheckedDirect, meta.ID)
		s.lastImpAPI[meta.ID] = curAPI
		for f, text := range curSnap {
			if d := s.docs[f]; d != nil {
				d.impCheckedText = text
			}
		}
		s.mu.Unlock()
	}

	if needFar || (needDirect && len(farShown) > 0) {
		if impCtx.Err() != nil || s.noBackground() {
			return impAborted
		}
		var far []*pkgMeta
		skippedFar := 0
		if needFar {
			if len(farClean) > maxFarImporters {
				skippedFar = len(farClean) - maxFarImporters
				farClean = farClean[:maxFarImporters]
			}
			far = append(farShown, farClean...)
		} else {
			far = farShown
		}
		if len(far) > 0 {
			s.cfg.Log("checking %d far importers of %s", len(far), meta.Path)
			prep, ok := s.prepareImporterWorker(impCtx, far)
			if !ok {
				return impAborted
			}
			if !s.execImporterWorker(impCtx, prep, meta.ID, true) {
				return impAborted
			}
		}
		if skippedFar > 0 {
			s.cfg.Log("skipped %d far importers of %s", skippedFar, meta.Path)
		}
		if needFar {
			s.mu.Lock()
			if impCtx.Err() != nil || s.noBackground() {
				s.mu.Unlock()
				return impAborted
			}
			s.lastFarImpAPI[meta.ID] = curAPI
			s.mu.Unlock()
		}
	}
	if f := onImporterDone.Load(); f != nil {
		(*f)(path, true)
	}
	return impDone
}

// exportedDecls returns the source of the exported top-level declarations
// and exported methods of a Go file by name (functions without their bodies).
func exportedDecls(path string, text []byte) map[string]string {
	out := map[string]string{}
	fset := token.NewFileSet()
	af, _ := parser.ParseFile(fset, path, text, parser.SkipObjectResolution)
	if af == nil {
		return out
	}
	src := func(from, to token.Pos) string {
		a, b := fset.PositionFor(from, false).Offset, fset.PositionFor(to, false).Offset
		if a < 0 || b > len(text) || a > b {
			return ""
		}
		return string(text[a:b])
	}
	for _, d := range af.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				end := d.End()
				if d.Body != nil {
					end = d.Body.Lbrace
				}
				if d.Recv == nil {
					out[d.Name.Name] = src(d.Pos(), end)
				} else if rn := recvBaseName(d.Recv); rn != "" && ast.IsExported(rn) {
					out[rn+"."+d.Name.Name] = src(d.Pos(), end)
				}
			}
		case *ast.GenDecl:
			for _, sp := range d.Specs {
				switch sp := sp.(type) {
				case *ast.TypeSpec:
					if sp.Name.IsExported() {
						out[sp.Name.Name] = src(sp.Pos(), sp.End())
					}
				case *ast.ValueSpec:
					for _, id := range sp.Names {
						if id.IsExported() {
							out[id.Name] = src(sp.Pos(), sp.End())
						}
					}
				}
			}
		}
	}
	return out
}

// changedDecls returns the exported names whose declarations differ between
// two versions of a file, added and removed ones included. For a changed
// method on an exported type T, T is returned so callers naming pkg.T match.
func changedDecls(path string, old, new []byte) []string {
	a, b := exportedDecls(path, old), exportedDecls(path, new)
	var out []string
	add := func(n string) {
		if recv, _, ok := strings.Cut(n, "."); ok {
			n = recv
		}
		out = append(out, n)
	}
	for n, s := range a {
		if b[n] != s {
			add(n)
		}
	}
	for n := range b {
		if _, ok := a[n]; !ok {
			add(n)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// splitByMentions partitions metas into those whose files name pkg.N for at
// least one N in names (ordered most-mentioning files first) and the rest
// (in their original order).
func splitByMentions(metas []*pkgMeta, pkg string, names []string) (named, other []*pkgMeta) {
	if len(names) == 0 || pkg == "" {
		return nil, slices.Clone(metas)
	}
	score := map[string]int{}
	for _, m := range metas {
		for _, f := range m.Files {
			b, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			for _, n := range names {
				if bytes.Contains(b, []byte(pkg+"."+n)) {
					score[m.ID]++
					break
				}
			}
		}
	}
	for _, m := range metas {
		if score[m.ID] > 0 {
			named = append(named, m)
		} else {
			other = append(other, m)
		}
	}
	slices.SortStableFunc(named, func(a, b *pkgMeta) int { return score[b.ID] - score[a.ID] })
	return named, other
}

// byMentions orders metas by the number of their files that name pkg.N for
// a name N of names, most first; the order of the others stays.
func byMentions(metas []*pkgMeta, pkg string, names []string) []*pkgMeta {
	named, other := splitByMentions(metas, pkg, names)
	return append(named, other...)
}

// quickImporters bounds the direct importers the daemon checks itself after
// a change of declarations; the worker checks every importer.
const quickImporters = 8

func (s *server) anyOpen(meta *pkgMeta) bool {
	return slices.ContainsFunc(meta.Files, func(f string) bool { return s.docs[f] != nil })
}

func firstOpen(meta *pkgMeta, docs map[string]*doc) string {
	for _, f := range meta.Files {
		if docs[f] != nil {
			return f
		}
	}
	return ""
}

// publishPkg publishes the diagnostics of every file of a package: the
// live check for open files, the worker's for the others.
func (s *server) publishPkg(meta *pkgMeta, live *checked) {
	w := s.worker[meta.ID]
	for f := range s.files[meta.ID] {
		var ds []diag
		var text []byte
		if s.docs[f] != nil && live != nil {
			ds = live.diags[f]
			text = s.docs[f].text
			if s.workerVer[meta.ID][f] == s.docs[f].version {
				// The worker saw this version: add what only it reports
				// (analyzers).
				for _, d := range w[f] {
					if d.Source != "compiler" && d.Source != "syntax" && d.Source != "go list" {
						ds = append(slices.Clip(ds), d)
					}
				}
			}
		} else {
			ds = w[f]
			if len(ds) > 0 {
				text, _ = s.source(f)
			}
		}
		d := s.docs[f]
		if len(ds) == 0 && !s.shown[f] && (d == nil || s.pubVer[f] == d.version) {
			// Nothing to clear, and the client has an answer for this version.
			continue
		}
		if d != nil {
			s.pubVer[f] = d.version
		}
		s.shown[f] = len(ds) > 0
		s.publish(f, text, ds)
	}
}

func (s *server) publish(file string, text []byte, ds []diag) {
	out := []lspDiag{}
	for _, d := range ds {
		sev := d.Severity
		if sev == 0 {
			sev = 1
		}
		out = append(out, lspDiag{Range: rangeOf(text, d.Line, d.Col, d.EndLine, d.EndCol), Severity: sev, Source: d.Source, Message: d.Msg})
	}
	params := map[string]any{"uri": pathURI(file), "diagnostics": out}
	if d := s.docs[file]; d != nil {
		params["version"] = d.version
	}
	_ = s.out.write(message{JSONRPC: "2.0", Method: "textDocument/publishDiagnostics", Params: raw(params)})
}

// objectAt returns the checked package of path and the object named by
// the identifier at pos.
func (s *server) objectAt(path string, pos lspPos) (*checked, *ast.Ident, types.Object, error) {
	c, err := s.checkedFor(path)
	if err != nil {
		return nil, nil, nil, err
	}
	af := c.files[path]
	text := c.text[path]
	if af == nil || text == nil {
		s.cfg.Log("%s is not a checked file of package %s (files %v)", path, c.meta.ID, c.meta.Files)
		return c, nil, nil, nil
	}
	off := offsetOf(text, pos.Line, byteCol(lineAt(text, pos.Line), pos.Character))
	tf := c.fset.File(af.Pos())
	if tf == nil || off > tf.Size() {
		return c, nil, nil, nil
	}
	p := tf.Pos(off)
	var id *ast.Ident
	ast.Inspect(af, func(n ast.Node) bool {
		if n == nil || id != nil || p < n.Pos() || p > n.End() {
			return false
		}
		if x, ok := n.(*ast.Ident); ok && p <= x.End() {
			id = x
		}
		return true
	})
	if id == nil {
		return c, nil, nil, nil
	}
	obj := c.info.Uses[id]
	if obj == nil {
		obj = c.info.Defs[id]
	}
	return c, id, obj, nil
}

// position returns the file and byte position of obj.
func (s *server) position(c *checked, obj types.Object) (token.Position, bool) {
	if obj.Pkg() == nil {
		return s.builtinPos(obj.Name())
	}
	if obj.Pkg() == c.pkg {
		p := c.fset.PositionFor(obj.Pos(), false)
		return p, p.IsValid()
	}
	// Export data keeps the line of a declaration but not its column, and
	// names standard library files from $GOROOT: find the column of the
	// name on that line in the declarations of the file.
	// A FileSet is safe for concurrent use: no realm lock, which a check
	// holds for long.
	p := s.getRealm().fset.PositionFor(obj.Pos(), false)
	if !p.IsValid() {
		return p, false
	}
	if rest, ok := strings.CutPrefix(p.Filename, "$GOROOT"); ok {
		p.Filename = filepath.Join(s.goroot(), filepath.FromSlash(rest))
	}
	if af := s.parseDecls(p.Filename); af != nil {
		col := 0
		ast.Inspect(af, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && col == 0 && id.Name == obj.Name() {
				if q := s.pfset.PositionFor(id.Pos(), false); q.Line == p.Line {
					col = q.Column
				}
			}
			return col == 0
		})
		if col > 0 {
			p.Column = col
		}
	}
	return p, true
}

func (s *server) goroot() string {
	if s.gorootDir == "" {
		// A go env that stops with the session is not kept.
		s.gorootDir, _ = goEnvCtx(s.goCtx(false), s.cfg.Env, "GOROOT")
	}
	return s.gorootDir
}

func (s *server) builtinPos(name string) (token.Position, bool) {
	f := filepath.Join(s.goroot(), "src", "builtin", "builtin.go")
	af := s.parseDecls(f)
	if af == nil {
		return token.Position{}, false
	}
	var found token.Pos
	for _, d := range af.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.Name == name {
				found = d.Name.Pos()
			}
		case *ast.GenDecl:
			for _, sp := range d.Specs {
				switch sp := sp.(type) {
				case *ast.TypeSpec:
					if sp.Name.Name == name {
						found = sp.Name.Pos()
					}
				case *ast.ValueSpec:
					for _, n := range sp.Names {
						if n.Name == name {
							found = n.Pos()
						}
					}
				}
			}
		}
	}
	if !found.IsValid() {
		return token.Position{}, false
	}
	return s.pfset.PositionFor(found, false), true
}

// parseDecls parses a file for its declarations and doc comments (a small
// cache, for hover and definition outside the checked packages).
func (s *server) parseDecls(path string) *ast.File {
	if af, ok := s.parsed[path]; ok {
		return af
	}
	text, ok := s.source(path)
	if !ok {
		return nil
	}
	if len(s.parsed) >= 32 {
		s.parsed = map[string]*ast.File{}
		s.pfset = token.NewFileSet()
	}
	af, _ := parser.ParseFile(s.pfset, path, text, parser.ParseComments|parser.SkipObjectResolution)
	if af != nil {
		stripBodies(af)
	}
	s.parsed[path] = af
	return af
}

func (s *server) locationOf(p token.Position, name string) (location, bool) {
	text, ok := s.source(p.Filename)
	if !ok {
		return location{}, false
	}
	line, col := p.Line-1, max(p.Column-1, 0)
	return location{URI: pathURI(p.Filename), Range: rangeOf(text, line, col, line, col+len(name))}, true
}

func (s *server) definition(path string, pos lspPos) (any, error) {
	c, _, obj, err := s.objectAt(path, pos)
	if err != nil || obj == nil {
		return nil, err
	}
	p, ok := s.position(c, obj)
	if !ok {
		return nil, nil
	}
	loc, ok := s.locationOf(p, obj.Name())
	if !ok {
		return nil, nil
	}
	return []location{loc}, nil
}

func (s *server) hover(path string, pos lspPos) (any, error) {
	c, id, obj, err := s.objectAt(path, pos)
	if err != nil || obj == nil {
		return nil, err
	}
	qual := func(p *types.Package) string {
		if p == c.pkg {
			return ""
		}
		return p.Name()
	}
	value := "```go\n" + s.hoverInst(c, id, obj, qual) + "\n```"
	if p, ok := s.position(c, obj); ok {
		if d := s.docOf(c, obj, p); d != "" {
			value += "\n\n---\n\n" + strings.TrimSpace(d)
		}
	}
	text := c.text[path]
	tf := c.fset.File(id.Pos())
	start := tf.PositionFor(id.Pos(), false)
	end := tf.PositionFor(id.End(), false)
	return map[string]any{
		"contents": map[string]any{"kind": "markdown", "value": value},
		"range":    rangeOf(text, start.Line-1, start.Column-1, end.Line-1, end.Column-1),
	}, nil
}

func strconnQuote(s string) string { return fmt.Sprintf("%q", s) }

// docOf returns the doc comment of the declaration of obj at p.
func (s *server) docOf(c *checked, obj types.Object, p token.Position) string {
	var af *ast.File
	var fset *token.FileSet
	if obj.Pkg() == c.pkg && c.files[p.Filename] != nil {
		af, fset = c.files[p.Filename], c.fset
	} else {
		af, fset = s.parseDecls(p.Filename), s.pfset
	}
	if af == nil {
		return ""
	}
	at := func(n *ast.Ident) bool {
		q := fset.PositionFor(n.Pos(), false)
		return q.Line == p.Line && q.Column == p.Column
	}
	var doc string
	ast.Inspect(af, func(n ast.Node) bool {
		if doc != "" {
			return false
		}
		switch n := n.(type) {
		case *ast.FuncDecl:
			if at(n.Name) && n.Doc != nil {
				doc = n.Doc.Text()
			}
		case *ast.GenDecl:
			for _, sp := range n.Specs {
				var names []*ast.Ident
				var d *ast.CommentGroup
				switch sp := sp.(type) {
				case *ast.TypeSpec:
					names, d = []*ast.Ident{sp.Name}, sp.Doc
				case *ast.ValueSpec:
					names, d = sp.Names, sp.Doc
					if d == nil {
						d = sp.Comment
					}
				}
				if d == nil && len(n.Specs) == 1 {
					d = n.Doc
				}
				if d != nil && slices.ContainsFunc(names, at) {
					doc = d.Text()
				}
			}
		case *ast.Field:
			d := n.Doc
			if d == nil {
				d = n.Comment
			}
			if d != nil && slices.ContainsFunc(n.Names, at) {
				doc = d.Text()
			}
		}
		return true
	})
	return doc
}

// checkCaller names the first function above the check machinery on the
// stack: the handler or background path that asked for a check (the log).
func checkCaller() string {
	pc := make([]uintptr, 16)
	n := runtime.Callers(2, pc)
	frames := runtime.CallersFrames(pc[:n])
	for {
		f, more := frames.Next()
		name := f.Function
		if i := strings.LastIndex(name, "."); i >= 0 {
			name = name[i+1:]
		}
		switch name {
		case "planCheck", "checkedAt", "checkedFor", "checkJobFor", "func1", "func2", "func3":
		default:
			if name != "" {
				return name
			}
		}
		if !more {
			return "?"
		}
	}
}

// id names the realm for the log: its address and when it was made.
func (r *realm) id() string {
	if r == nil {
		return "-"
	}
	return fmt.Sprintf("%p@%s", r, r.born.Format("15:04:05"))
}
