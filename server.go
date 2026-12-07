package golsp

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
)

// Config sets up a server.
type Config struct {
	// Env is the environment of the go command.
	Env []string
	// Log, if set, gets one line per event worth a trace.
	Log func(format string, args ...any)
	// Worker runs a whole-package check. Nil runs it in this process
	// (tests); the marmot command runs it in a child process.
	Worker func(CheckRequest) (CheckResult, error)
	// NoMemoryLimit leaves the garbage collector settings alone (tests and
	// the daemon, which sets them once).
	NoMemoryLimit bool
	// Shared, if set, holds state that sessions of one daemon share.
	Shared *Shared
	// Indexer computes package indexes. Nil runs it in this process
	// (tests); the marmot command runs it in child processes.
	Indexer func(IndexRequest) ([]*Index, error)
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
	std    map[string][]string // standard library import paths by environment
}

// NewShared returns an empty Shared.
func NewShared() *Shared {
	return &Shared{realms: map[string]*realm{}, idx: &sharedIndex{store: newSegStore(""), hasher: &hasher{files: map[string]fileHash{}}, graphs: map[string]*graphEntry{}, keys: map[*graph]*keys{}}}
}

// sharedChecks bounds the checked packages that the sessions share.
const sharedChecks = 16

type sharedCheck struct {
	key string
	c   *checked
}

func (sh *Shared) check(key string) *checked {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	for i, e := range sh.checks {
		if e.key == key {
			sh.checks = slices.Insert(slices.Delete(sh.checks, i, i+1), 0, e)
			return e.c
		}
	}
	return nil
}

func (sh *Shared) keep(key string, c *checked) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.checks = slices.Insert(sh.checks, 0, sharedCheck{key, c})
	if len(sh.checks) > sharedChecks {
		sh.checks = sh.checks[:sharedChecks]
	}
}

// rootOf returns the workspace root of dir, cached.
func (sh *Shared) rootOf(env []string, dir string) string {
	k := envKey(env) + "\x00" + dir
	sh.rootMu.Lock()
	r, ok := sh.roots[k]
	sh.rootMu.Unlock()
	if ok {
		return r
	}
	r = workspaceRoot(env, dir)
	sh.rootMu.Lock()
	if sh.roots == nil {
		sh.roots = map[string]string{}
	}
	sh.roots[k] = r
	sh.rootMu.Unlock()
	return r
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
}

type server struct {
	cfg       Config
	out       *writer
	mu        sync.Mutex
	docs      map[string]*doc
	metas     map[string]*pkgMeta // by file
	realm     *realm
	tmp       string
	cache     []*checked                   // most recent first
	worker    map[string]map[string][]diag // package ID -> file -> diagnostics
	wgen      map[string]int               // package ID -> generation of the worker run
	shown     map[string]bool              // files with diagnostics published
	timers    map[string]*time.Timer       // package ID -> pending diagnose
	files     map[string]map[string]bool   // package ID -> its files (for publishing)
	parsed    map[string]*ast.File         // declaration files parsed for hover (small cache)
	pfset     *token.FileSet
	closed    bool
	gorootDir string
	roots     map[string]string // file -> workspace root
	wsRoot    string            // the client's root folder
	pubVer    map[string]int    // open file -> version of the last publish
}

const maxChecked = 8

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
	tmp, err := os.MkdirTemp("", "marmot-lsp-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	s := &server{cfg: cfg, out: &writer{w: out}, docs: map[string]*doc{}, metas: map[string]*pkgMeta{}, tmp: tmp,
		worker: map[string]map[string][]diag{}, wgen: map[string]int{}, shown: map[string]bool{}, timers: map[string]*time.Timer{},
		files: map[string]map[string]bool{}, parsed: map[string]*ast.File{}, pfset: token.NewFileSet(), roots: map[string]string{}, pubVer: map[string]int{}}
	r := newReader(in)
	for {
		m, err := r.read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if m.Method == "exit" {
			return nil
		}
		s.handle(m)
	}
}

func (s *server) reply(m *message, result any, err error) {
	if !m.isRequest() {
		return
	}
	resp := message{JSONRPC: "2.0", ID: m.ID}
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

func (s *server) handle(m *message) {
	defer func() {
		if e := recover(); e != nil {
			s.cfg.Log("panic in %s: %v\n%s", m.Method, e, debug.Stack())
			s.reply(m, nil, fmt.Errorf("internal error in %s: %v", m.Method, e))
		}
	}()
	var p tdParams
	_ = json.Unmarshal(m.Params, &p)
	path := uriPath(p.TextDocument.URI)
	switch m.Method {
	case "initialize":
		var ip struct {
			RootURI          string `json:"rootUri"`
			WorkspaceFolders []struct {
				URI string `json:"uri"`
			} `json:"workspaceFolders"`
		}
		_ = json.Unmarshal(m.Params, &ip)
		if ip.RootURI == "" && len(ip.WorkspaceFolders) > 0 {
			ip.RootURI = ip.WorkspaceFolders[0].URI
		}
		if ip.RootURI != "" {
			s.mu.Lock()
			s.wsRoot = uriPath(ip.RootURI)
			s.mu.Unlock()
		}
		s.reply(m, map[string]any{
			"capabilities": map[string]any{
				"textDocumentSync":        map[string]any{"openClose": true, "change": 1, "save": map[string]any{"includeText": false}},
				"definitionProvider":      true,
				"hoverProvider":           true,
				"referencesProvider":      true,
				"implementationProvider":  true,
				"renameProvider":          true,
				"documentSymbolProvider":  true,
				"workspaceSymbolProvider": true,
				"completionProvider":      map[string]any{"triggerCharacters": []string{"."}},
			},
			"serverInfo": map[string]any{"name": "marmot-golsp"},
		}, nil)
	case "initialized", "$/cancelRequest", "workspace/didChangeConfiguration", "$/setTrace":
	case "shutdown":
		s.reply(m, nil, nil)
	case "textDocument/didOpen":
		if !strings.HasSuffix(path, ".go") {
			return
		}
		s.mu.Lock()
		s.docs[path] = &doc{text: []byte(p.TextDocument.Text), version: p.TextDocument.Version}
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
		s.staleFor(path)
		s.mu.Unlock()
		s.schedule(path, 300*time.Millisecond, false)
	case "textDocument/didSave":
		s.mu.Lock()
		s.staleGraphs()
		s.dropRealm()
		s.metas = map[string]*pkgMeta{}
		s.mu.Unlock()
		s.schedule(path, 0, true)
	case "textDocument/didClose":
		s.mu.Lock()
		delete(s.docs, path)
		s.staleFor(path)
		s.mu.Unlock()
		s.schedule(path, 0, false)
	case "workspace/didChangeWatchedFiles":
		s.mu.Lock()
		s.staleGraphs()
		s.dropRealm()
		s.metas = map[string]*pkgMeta{}
		s.cache = nil
		s.mu.Unlock()
	case "textDocument/definition":
		s.mu.Lock()
		res, err := s.definition(path, p.Position)
		s.mu.Unlock()
		s.reply(m, res, err)
	case "textDocument/typeDefinition":
		s.mu.Lock()
		res, err := s.typeDefinition(path, p.Position)
		s.mu.Unlock()
		s.reply(m, res, err)
	case "textDocument/documentHighlight":
		s.mu.Lock()
		res, err := s.documentHighlight(path, p.Position)
		s.mu.Unlock()
		s.reply(m, res, err)
	case "textDocument/signatureHelp":
		s.mu.Lock()
		res, err := s.signatureHelp(path, p.Position)
		s.mu.Unlock()
		s.reply(m, res, err)
	case "textDocument/formatting":
		s.mu.Lock()
		res, err := s.formatting(path)
		s.mu.Unlock()
		s.reply(m, res, err)
	case "textDocument/codeAction":
		var cp struct {
			Context struct {
				Only []string `json:"only"`
			} `json:"context"`
		}
		_ = json.Unmarshal(m.Params, &cp)
		s.mu.Lock()
		res, err := s.codeActions(p.TextDocument.URI, path, cp.Context.Only)
		s.mu.Unlock()
		s.reply(m, res, err)
	case "workspace/symbol":
		var wp struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(m.Params, &wp)
		s.mu.Lock()
		res, err := s.workspaceSymbols(wp.Query)
		s.mu.Unlock()
		s.reply(m, res, err)
	case "textDocument/documentSymbol":
		s.mu.Lock()
		res, err := s.documentSymbols(path)
		s.mu.Unlock()
		s.reply(m, res, err)
	case "textDocument/completion":
		s.mu.Lock()
		res, err := s.completion(path, p.Position)
		s.mu.Unlock()
		s.reply(m, res, err)
	case "textDocument/references":
		var rp struct {
			Context struct {
				IncludeDeclaration bool `json:"includeDeclaration"`
			} `json:"context"`
		}
		_ = json.Unmarshal(m.Params, &rp)
		s.mu.Lock()
		res, err := s.references(path, p.Position, rp.Context.IncludeDeclaration)
		s.mu.Unlock()
		s.reply(m, res, err)
	case "textDocument/implementation":
		s.mu.Lock()
		res, err := s.implementation(path, p.Position)
		s.mu.Unlock()
		s.reply(m, res, err)
	case "textDocument/rename":
		var rp struct {
			NewName string `json:"newName"`
		}
		_ = json.Unmarshal(m.Params, &rp)
		s.mu.Lock()
		res, err := s.rename(path, p.Position, rp.NewName)
		s.mu.Unlock()
		s.reply(m, res, err)
	case "textDocument/hover":
		s.mu.Lock()
		res, err := s.hover(path, p.Position)
		s.mu.Unlock()
		s.reply(m, res, err)
	default:
		if m.isRequest() {
			_ = s.out.write(message{JSONRPC: "2.0", ID: m.ID, Error: &rpcError{Code: -32601, Message: "method not supported: " + m.Method}})
		}
	}
}

// staleFor drops what an edit of path invalidates: checked packages that
// contain it, and the realm if its package was imported from export data.
func (s *server) staleFor(path string) {
	s.index().gen.Add(1)
	s.cache = slices.DeleteFunc(s.cache, func(c *checked) bool { return slices.Contains(c.meta.Files, path) })
	if meta := s.metas[path]; meta != nil && s.realm != nil && s.realm.hasRead(meta.Path) {
		s.dropRealm()
	}
	if s.realm != nil && s.realm.overlay == "" {
		// The first unsaved document: leave the shared realm.
		s.realm = nil
	}
}

// dropRealm forgets the realm; a shared one is marked stale for every
// session.
func (s *server) dropRealm() {
	if s.realm != nil {
		s.realm.mu.Lock()
		s.realm.stale = true
		s.realm.mu.Unlock()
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

// getRealm returns the realm, making a new one with an overlay of the
// unsaved documents.
func (s *server) getRealm() *realm {
	if s.realm != nil {
		s.realm.mu.Lock()
		stale := s.realm.stale
		s.realm.mu.Unlock()
		if !stale {
			return s.realm
		}
		s.realm = nil
	}
	dirty := map[string][]byte{}
	for path, d := range s.docs {
		if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, d.text) {
			dirty[path] = d.text
		}
	}
	if len(dirty) == 0 && s.cfg.Shared != nil {
		sh := s.cfg.Shared
		// One realm per environment and root folder: worktrees of a module
		// have the same import paths but their own export data.
		k := envKey(s.cfg.Env) + "\x00" + s.wsRoot
		sh.mu.Lock()
		r := sh.realms[k]
		if r == nil || r.stale {
			r = newRealm(s.cfg.Env, "")
			sh.realms[k] = r
		}
		sh.mu.Unlock()
		s.realm = r
		return r
	}
	dir, _ := os.MkdirTemp(s.tmp, "ov")
	ov, err := writeOverlay(dir, dirty)
	if err != nil {
		s.cfg.Log("overlay: %v", err)
		ov = ""
	}
	s.realm = newRealm(s.cfg.Env, ov)
	return s.realm
}

func (s *server) metaFor(path string) (*pkgMeta, error) {
	if m := s.metas[path]; m != nil {
		return m, nil
	}
	var m *pkgMeta
	if s.cfg.Shared != nil {
		// From the workspace graph when it costs no go list.
		root := s.roots[path]
		if root == "" {
			root = s.cfg.Shared.rootOf(s.cfg.Env, dirOf(path))
		}
		if m = metaFromGraph(s.cheapGraph(root), path); m != nil {
			s.roots[path] = root
		}
	}
	if m == nil {
		var err error
		if m, err = pkgFor(s.cfg.Env, path, s.getRealm().overlay); err != nil {
			return nil, err
		}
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
	meta, err := s.metaFor(path)
	if err != nil {
		return nil, err
	}
	bodies := map[string]bool{path: true}
	for _, f := range meta.Files {
		if s.docs[f] != nil {
			bodies[f] = true
		}
	}
	key := meta.ID + "|" + strings.Join(slices.Sorted(maps.Keys(bodies)), ",")
	for i, c := range s.cache {
		if c.key == key && c.meta == meta {
			s.cache = slices.Insert(slices.Delete(s.cache, i, i+1), 0, c)
			return c, nil
		}
	}
	r := s.getRealm()
	// Sessions that check the same files against the same realm share the
	// result.
	h := sha256.New()
	fmt.Fprintf(h, "%p\x00%s\x00%s\x00", r, key, strings.Join(meta.Files, "\x00"))
	for _, f := range slices.Sorted(maps.Keys(bodies)) {
		text, _ := s.source(f)
		fmt.Fprintf(h, "%d\x00", len(text))
		h.Write(text)
	}
	skey := string(h.Sum(nil))
	c := s.cfg.Shared.check(skey)
	if c == nil {
		r.mu.Lock()
		c = check(r, meta, s.source, bodies, false)
		r.mu.Unlock()
		if tm := c.timing; tm.parse+tm.list+tm.check > 50*time.Millisecond {
			s.cfg.Log("check %s (%d files): parse %v, go list %v, type check %v", meta.ID, len(meta.Files), tm.parse, tm.list, tm.check)
		}
		c.key = key
		s.cfg.Shared.keep(skey, c)
	}
	s.cache = slices.Insert(s.cache, 0, c)
	if len(s.cache) > maxChecked {
		s.cache = s.cache[:maxChecked]
	}
	return c, nil
}

// schedule diagnoses the package of path after delay; withWorker also
// runs the whole-package check.
func (s *server) schedule(path string, delay time.Duration, withWorker bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.timers[path]; t != nil {
		t.Stop()
	}
	s.timers[path] = time.AfterFunc(delay, func() { s.diagnose(path, withWorker || delay > 0) })
}

func (s *server) diagnose(path string, withWorker bool) {
	s.mu.Lock()
	meta, err := s.metaFor(path)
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
	var live *checked
	if s.anyOpen(meta) {
		live, _ = s.checkedFor(firstOpen(meta, s.docs))
	}
	s.publishPkg(meta, live)
	if !withWorker {
		s.mu.Unlock()
		return
	}
	s.wgen[meta.ID]++
	gen := s.wgen[meta.ID]
	req := CheckRequest{File: path, Env: s.cfg.Env, Overlays: map[string]string{}}
	for p, d := range s.docs {
		req.Overlays[p] = string(d.text)
	}
	s.mu.Unlock()
	go func() {
		run := s.cfg.Worker
		if run == nil {
			run = RunCheck
		}
		res, err := run(req)
		if err != nil {
			s.cfg.Log("worker %s: %v", meta.ID, err)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.wgen[meta.ID] != gen {
			return
		}
		w := map[string][]diag{}
		for _, d := range res.Diags {
			w[d.File] = append(w[d.File], d)
		}
		s.worker[meta.ID] = w
		var live *checked
		if s.anyOpen(meta) {
			live, _ = s.checkedFor(firstOpen(meta, s.docs))
		}
		s.publishPkg(meta, live)
	}()
}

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
	type lspDiag struct {
		Range    lspRange `json:"range"`
		Severity int      `json:"severity"`
		Source   string   `json:"source"`
		Message  string   `json:"message"`
	}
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
		p := c.fset.Position(obj.Pos())
		return p, p.IsValid()
	}
	// Export data keeps the line of a declaration but not its column, and
	// names standard library files from $GOROOT: find the column of the
	// name on that line in the declarations of the file.
	r := s.getRealm()
	r.mu.Lock()
	p := r.fset.Position(obj.Pos())
	r.mu.Unlock()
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
				if q := s.pfset.Position(id.Pos()); q.Line == p.Line {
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
		s.gorootDir = goEnvOf(s.cfg.Env, "GOROOT")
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
	return s.pfset.Position(found), true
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
	start := tf.Position(id.Pos())
	end := tf.Position(id.End())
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
		q := fset.Position(n.Pos())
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
