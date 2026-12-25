package goplz

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/tools/go/gcexportdata"
)

// A realm holds the packages imported from export data, shared by every
// package the server checks against it. Packages are read lazily: only the
// direct imports of checked packages are read whole; their dependencies hold
// only the objects their export data mentions.
type realm struct {
	mu sync.Mutex // held while a package is checked against the realm
	// stale is atomic: a check holds mu for as long as go list runs, and
	// callers that hold Shared.mu must not wait for that.
	stale   atomic.Bool
	env     []string
	fset    *token.FileSet
	pkgs    map[string]*types.Package // by import path
	read    map[string]bool           // packages read whole
	exports map[string]listed         // by import path
	// listing holds the import paths that a go list of ensureUnlocked lists
	// now, without mu held; the channel closes when it ends.
	listing map[string]chan struct{}
	sizes   types.Sizes
	overlay string    // go command overlay of unsaved documents, or ""
	born    time.Time // when the realm was made: it reads files after it

	// A session with unsaved documents checks against a child of the shared
	// realm: it has the export listing of its base, and reads the packages
	// with unsaved documents (fromSource) from source with src, without
	// bodies. No go list runs for an edit.
	base       *realm
	fromSource map[string]bool // import paths
	src        sourceFunc
	key        string          // the declarations of the unsaved documents it reflects
	reach      map[string]bool // memo of reaches
	root       string          // the workspace root of a shared realm
	// listed, when set, receives what go list found (the manifest keeps it).
	listed func(map[string]listed)
	// exportReads counts the export files read by the realm and its
	// children (tests).
	exportReads atomic.Int64
	// sourceChecks counts the dependencies checked from source;
	// serialSourceChecks the ones that load checked one by one, outside a
	// prefetch (tests).
	sourceChecks, serialSourceChecks atomic.Int64
	// exportBytes sums the sizes of the export files the realm read: the
	// measure of its heap that bounds the shared realms (Shared.trimRealms).
	exportBytes atomic.Int64
	// used is when a session last asked for the realm (UnixNano).
	used atomic.Int64
	// srcKeys memoizes the source keys of packages (see srcKey), envKey
	// the build environment part of them.
	srcKeys map[string]string
	envKey  string
	// cached holds the listings that got an export cache entry since the
	// last flush to listed.
	cached map[string]listed
	// rec, when set, records what the checks of the realm read: the
	// listing of each package they load, and how they load it (the worker
	// cache, checkcache.go).
	rec *inputRec
	// listedFrom is the directory that go list resolved each listing
	// from (a module decides which version of an import it gets).
	listedFrom map[string]string
}

// child returns a realm for unsaved documents: the packages in fromSource
// come from src, everything else from r's export listing.
// childRealms counts child realms made (tests).
var childRealms atomic.Int64

// onSourceError, when set (tests), sees the type errors of dependencies
// checked from source.
var onSourceError func(path string, err error)

// countSource counts n dependencies checked from source in r, and in its
// base: tests sum the counters of a server's shared realms.
func (r *realm) countSource(n int64, serial bool) {
	for x := r; x != nil; x = x.base {
		x.sourceChecks.Add(n)
		if serial {
			x.serialSourceChecks.Add(n)
		}
	}
}

func (r *realm) child(fromSource map[string]bool, src sourceFunc, key string) *realm {
	childRealms.Add(1)
	c := newRealmSizes(r.env, "", r.sizes)
	c.fset = r.fset // one position space: the child shares packages of r
	r.mu.Lock()
	maps.Copy(c.exports, r.exports)
	r.mu.Unlock()
	c.base, c.fromSource, c.src, c.key = r, fromSource, src, key
	return c
}

// isStale reports whether r or its base was dropped.
func (r *realm) isStale() bool {
	st := r.stale.Load()
	if !st && r.base != nil {
		return r.base.isStale()
	}
	return st
}

type listed struct {
	Export  string
	Dir     string
	Name    string
	GoFiles []string
	Imports []string `json:",omitempty"` // resolved import paths
	// ImportMap maps an import path as written to the resolved path
	// where they differ (the vendored packages of the standard library).
	ImportMap map[string]string `json:",omitempty"`
	Error     string
}

// onParsed, when set (tests), is called when a check has parsed the files
// of meta, before it lists their imports.
var onParsed atomic.Pointer[func(meta *pkgMeta)]

// onAnalyzerRun, when set (tests), is called as each analyzer starts; a
// panic in it is a failed analyzer.
var onAnalyzerRun atomic.Pointer[func(name string)]

func newRealm(env []string, overlay string) *realm {
	r, _ := newRealmCtx(context.Background(), env, overlay)
	return r
}

// newRealmCtx is newRealm for the work of ctx: errPaused when the go env
// for its sizes is refused (goCmdCtx).
func newRealmCtx(ctx context.Context, env []string, overlay string) (*realm, error) {
	arch, err := goEnvCtx(ctx, env, "GOARCH")
	if err != nil {
		return nil, err
	}
	return newRealmSizes(env, overlay, types.SizesFor("gc", arch)), nil
}

func newRealmSizes(env []string, overlay string, sizes types.Sizes) *realm {
	return &realm{env: env, fset: token.NewFileSet(), pkgs: map[string]*types.Package{}, read: map[string]bool{},
		exports: map[string]listed{}, sizes: sizes, overlay: overlay, born: time.Now()}
}

func goEnvOf(env []string, k string) string {
	v, _ := goEnvCtx(context.Background(), env, k)
	return v
}

// goEnvCtx is goEnvOf for the work of ctx. Its only error is errPaused: a
// failed go env gives "".
func goEnvCtx(ctx context.Context, env []string, k string) (string, error) {
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], k+"="); ok && v != "" {
			return v, nil
		}
	}
	out, err := goCmdCtx(ctx, env, "", "env", k)
	if errors.Is(err, errPaused) {
		return "", err
	}
	if err != nil {
		return "", nil
	}
	return strings.TrimSpace(string(out)), nil
}

// ensure lists the export data of paths and their dependencies.
func (r *realm) ensure(dir string, paths []string) {
	r.ensureCtx(context.Background(), dir, paths)
}

// ensureCtx is ensure for the work of ctx. A listing refused in a pause
// records nothing: the packages stay missing, not failed.
func (r *realm) ensureCtx(ctx context.Context, dir string, paths []string) {
	if missing := r.missing(paths); len(missing) > 0 {
		if out, err := r.list(ctx, dir, missing); !errors.Is(err, errPaused) {
			r.merge(dir, missing, out)
		}
	}
}

// ensureUnlocked is ensure for a caller that holds r.mu and has not started
// to type check: go list runs with the lock released. A cold build cache can
// make it run for a minute, and other sessions read the realm meanwhile.
func (r *realm) ensureUnlocked(ctx context.Context, dir string, paths []string) {
	missing := r.missing(paths)
	// Another check may list some of them now: wait for its go list, then
	// list what is still missing (all of it, when that one was refused).
	for len(missing) > 0 && ctx.Err() == nil {
		done := r.listingNow(missing)
		missing = r.missing(paths) // the base may have listed them
		if done == nil {
			break
		}
		r.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		}
		r.mu.Lock()
		missing = r.missing(paths)
	}
	if len(missing) == 0 {
		return
	}
	done := make(chan struct{})
	if r.listing == nil {
		r.listing = map[string]chan struct{}{}
	}
	for _, p := range missing {
		r.listing[p] = done
	}
	out, err := func() ([]byte, error) {
		r.mu.Unlock()
		// Also after a panic: the caller's deferred unlock needs the lock.
		// The waiters go on once the caller lets the lock go, after merge.
		defer func() {
			r.mu.Lock()
			for _, p := range missing {
				if r.listing[p] == done {
					delete(r.listing, p)
				}
			}
			close(done)
		}()
		return r.list(ctx, dir, missing)
	}()
	if !errors.Is(err, errPaused) {
		r.merge(dir, missing, out)
	}
}

// listingNow returns the channel of a go list that lists one of paths now,
// in r or in its base, or nil. A child lists without an overlay, as its base
// does, so it takes what the base has listed since the child was made: an
// edit during the first go list of a package makes a child at once. The
// caller holds r.mu.
func (r *realm) listingNow(paths []string) chan struct{} {
	for _, p := range paths {
		if done := r.listing[p]; done != nil {
			return done
		}
	}
	if r.base == nil {
		return nil
	}
	r.base.mu.Lock()
	defer r.base.mu.Unlock()
	for p, l := range r.base.exports {
		if _, ok := r.exports[p]; !ok {
			r.exports[p] = l
		}
	}
	for _, p := range paths {
		if done := r.base.listing[p]; done != nil {
			return done
		}
	}
	return nil
}

func (r *realm) missing(paths []string) []string {
	var missing []string
	for _, p := range paths {
		if _, ok := r.exports[p]; !ok && p != "unsafe" && p != "C" {
			missing = append(missing, p)
		}
	}
	return missing
}

// list runs go list for missing; it reads only fields that do not change.
func (r *realm) list(ctx context.Context, dir string, missing []string) ([]byte, error) {
	// No -export: it compiles every package that the build cache lacks.
	// Packages without export data are checked from source once and then
	// read from the export cache.
	args := []string{"list", "-e", "-deps", "-json=ImportPath,Dir,Name,GoFiles,Imports,ImportMap,Error"}
	if r.overlay != "" {
		args = append(args, "-overlay", r.overlay)
	}
	return goCmdCtx(ctx, r.env, dir, append(args, missing...)...)
}

// merge records the output of list; entries already there stay.
func (r *realm) merge(dir string, missing []string, out []byte) {
	if r.listedFrom == nil {
		r.listedFrom = map[string]string{}
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var p struct {
			ImportPath string
			listed
			Error *struct{ Err string }
		}
		if dec.Decode(&p) != nil {
			break
		}
		if _, ok := r.exports[p.ImportPath]; ok {
			continue
		}
		r.listedFrom[p.ImportPath] = dir
		l := p.listed
		if p.Error != nil {
			l.Error = p.Error.Err
		}
		r.exports[p.ImportPath] = l
	}
	for _, p := range missing {
		if _, ok := r.exports[p]; !ok {
			r.exports[p] = listed{Error: "not found by go list"}
			r.listedFrom[p] = dir
		}
	}
	if r.listed != nil {
		r.listed(maps.Clone(r.exports))
	}
}

// importer imports for one package, through its import map.
type importer struct {
	ctx     context.Context // nil: foreground work
	r       *realm
	meta    *pkgMeta
	sources map[string]bool // packages being checked from source (cycle guard)
}

func (im *importer) Import(path string) (*types.Package, error) {
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	id := path
	if m, ok := im.meta.ImportMap[path]; ok {
		id = m
	}
	if i := strings.Index(id, " ["); i >= 0 {
		id = id[:i]
	}
	ctx := im.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return im.r.loadCtx(ctx, im.meta.Dir, id, im.sources)
}

func (r *realm) load(dir, path string, sources map[string]bool) (*types.Package, error) {
	return r.loadCtx(context.Background(), dir, path, sources)
}

// loadCtx is load for the work of ctx (goCmdCtx).
func (r *realm) loadCtx(ctx context.Context, dir, path string, sources map[string]bool) (*types.Package, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.read[path] {
		return r.pkgs[path], nil
	}
	r.ensureCtx(ctx, dir, []string{path})
	l := r.exports[path]
	if r.rec != nil {
		r.rec.put("l\x00"+path, listingDigest(l))
		r.rec.put("d\x00"+path, r.listedFrom[path])
		if r.base != nil {
			r.rec.fail() // a base realm's packages are not recorded
		}
	}
	if r.base != nil && !r.reaches(path) {
		// The unsaved documents cannot change it: the base realm's package.
		p, err := func() (*types.Package, error) {
			r.base.mu.Lock()
			defer r.base.mu.Unlock() // also after a panic in the load
			return r.base.loadCtx(ctx, dir, path, map[string]bool{})
		}()
		if err == nil {
			r.pkgs[path] = p
			r.read[path] = true
			return p, nil
		}
	}
	if l.Export == "" && l.Dir != "" && r.cacheable(path) {
		if f := r.cachedExport(path); f != "" {
			l.Export = f
			r.exports[path] = l
		}
	}
	if l.Export != "" && !r.fromSource[path] {
		if p, err := r.readExport(path, l.Export); err == nil {
			return p, nil
		}
	}
	if l.Dir == "" || sources[path] {
		msg := l.Error
		if msg == "" {
			msg = "no export data"
		}
		if r.rec != nil {
			if l.Export != "" && !r.fromSource[path] {
				// The export file failed: one that comes back at the same
				// path changes no listing. Nothing is kept.
				r.rec.fail()
			} else {
				r.rec.put("e\x00"+path, "")
			}
		}
		return nil, fmt.Errorf("%s", msg)
	}
	// No export data (not listed with -export, not in the export cache, or
	// the package does not compile): its declarations from source, without
	// function bodies.
	r.countSource(1, true)
	if r.rec != nil {
		r.rec.put("s\x00"+path, "")
	}
	sources[path] = true
	fset := r.fset // positions of its objects resolve through the realm
	var files []*ast.File
	for _, f := range l.GoFiles {
		var src any // nil: the parser reads the file (a nil []byte is an empty file)
		if r.src != nil {
			if text, ok := r.src(filepath.Join(l.Dir, f)); ok {
				src = text
			} else if r.rec != nil {
				continue // the record says missing: the parser reads nothing else
			}
		}
		af, _ := parser.ParseFile(fset, filepath.Join(l.Dir, f), src, parser.SkipObjectResolution)
		if af != nil {
			emptyBodies(af)
			files = append(files, af)
		}
	}
	meta := &pkgMeta{ID: path, Path: path, Name: l.Name, Dir: l.Dir, ImportMap: l.ImportMap}
	nerr := 0
	conf := types.Config{Importer: &importer{ctx: ctx, r: r, meta: meta, sources: sources}, Error: func(err error) {
		if softError(err) {
			return // imports used only in the emptied bodies
		}
		nerr++
		if f := onSourceError; f != nil {
			f(path, err)
		}
	}, FakeImportC: true, Sizes: r.sizes, IgnoreFuncBodies: true}
	p, _ := conf.Check(path, fset, files, nil)
	if refusedIn(ctx) || ctx.Err() != nil {
		// A listing that it needed was refused in a pause, or the check was
		// cancelled: its errors may be wrong. The realm keeps nothing of it.
		return p, nil
	}
	if old := r.pkgs[path]; old != nil && old != p {
		// Other export data mentioned it already; those objects stay.
		return old, nil
	}
	r.pkgs[path] = p
	r.read[path] = true
	if nerr == 0 && len(files) == len(l.GoFiles) && r.cacheable(path) {
		if f := r.writeExport(path, p); f != "" {
			l.Export = f
			r.exports[path] = l
			if r.cached == nil {
				r.cached = map[string]listed{}
			}
			r.cached[path] = l
		}
	}
	return p, nil
}

// listedPath reports whether the realm, or its base, has listed path:
// loading it then runs no go list.
func (r *realm) listedPath(path string) bool {
	if _, ok := r.exports[path]; ok {
		return true
	}
	if r.base != nil {
		r.base.mu.Lock()
		defer r.base.mu.Unlock()
		_, ok := r.base.exports[path]
		return ok
	}
	return false
}

// reaches reports whether path imports, directly or not, a package that a
// child realm reads from source, or is one; unknown imports count as yes.
func (r *realm) reaches(path string) bool {
	if r.reach == nil {
		r.reach = map[string]bool{}
	}
	if v, ok := r.reach[path]; ok {
		return v
	}
	if path == "unsafe" || path == "C" {
		return false
	}
	r.reach[path] = true // cycles and the walk below
	l, ok := r.exports[path]
	// A package without export data is not a yes: the base realm checks it
	// from source once, from the files on disk, which are the files the
	// child would read when none of its imports is unsaved.
	v := r.fromSource[path] || !ok
	for _, q := range l.Imports {
		if v {
			break
		}
		v = r.reaches(q)
	}
	r.reach[path] = v
	return v
}

func (r *realm) readExport(path, file string) (*types.Package, error) {
	r.exportReads.Add(1)
	if r.base != nil {
		r.base.exportReads.Add(1)
		// The importer may add objects to packages shared with the base.
		r.base.mu.Lock()
		defer r.base.mu.Unlock()
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var in io.Reader = f
	var sum string
	if r.rec != nil {
		// The bytes that the record names are the bytes read.
		b, err := io.ReadAll(f)
		if err != nil {
			return nil, err
		}
		in, sum = bytes.NewReader(b), digest(b)
	}
	// go list -export before Go 1.28 writes export data inside an archive,
	// which only NewReader unwraps.
	rd, err := exportReader(in)
	if err != nil {
		return nil, err
	}
	p, err := gcexportdata.Read(rd, r.fset, r.pkgs, path)
	if err != nil {
		return nil, err
	}
	if r.rec != nil {
		r.rec.put("x\x00"+path, sum)
	}
	if fi, err := f.Stat(); err == nil {
		r.exportBytes.Add(fi.Size())
	}
	r.read[path] = true
	return p, nil
}

func stripBodies(f *ast.File) {
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok {
			fd.Body = nil
		}
	}
	f.Comments = nil // doc comments stay reachable from their declarations
}

// diag is one diagnostic, in byte positions (0-based line, byte column).
// checkLocked is checkCtx with no bodies map, under r.mu: the lock goes
// also after a panic.
func (r *realm) checkLocked(ctx context.Context, meta *pkgMeta, src sourceFunc, full bool) *checked {
	r.mu.Lock()
	defer r.mu.Unlock()
	return checkCtx(ctx, r, meta, src, nil, full)
}

// onCheck, when set (tests), is called with the file count of each check
// as it starts and as it ends.
var onCheck atomic.Pointer[func(files int, start bool)]

type diag struct {
	File      string
	Line, Col int
	EndLine   int
	EndCol    int
	Msg       string
	Source    string
	Severity  int    `json:",omitempty"` // LSP severity; 0 means error
	Pkg       string `json:",omitempty"` // the package ID, from the worker
	Fixes     []fix  `json:",omitempty"`
}

// fix is a suggested fix of an analyzer diagnostic.
type fix struct {
	Msg   string
	Edits []fixEdit
}

type fixEdit struct {
	File                       string
	Line, Col, EndLine, EndCol int // 0-based lines, byte columns
	NewText                    string
}

// checked is a type checked package.
type checked struct {
	meta   *pkgMeta
	fset   *token.FileSet
	files  map[string]*ast.File
	bodies map[string]bool // files checked with function bodies
	pkg    *types.Package
	info   *types.Info
	diags  map[string][]diag // by file; only files with bodies
	text   map[string][]byte // contents of the files with bodies
	key    string
	list   []*ast.File // the files in check order
	sizes  types.Sizes
	timing struct{ parse, list, check time.Duration }
	// paused: a go command of the check was refused in a heap pause, so
	// its errors may be wrong (checkCtx).
	paused bool
	// hasErr: the package had a syntax or non-soft type error.
	hasErr bool
	realm  *realm // the realm it was checked against
	// fileNames holds the names that the file scopes of slimmed files
	// declare (see slim).
	fileNames map[string]bool
	// readFile, when set, is the reader of the analyzers (the worker's
	// snapshot); analysisFailed is set when an analyzer failed.
	readFile       func(string) ([]byte, error)
	analysisFailed bool
}

// source returns the text of a file: the open document or the file on disk.
type sourceFunc func(path string) ([]byte, bool)

// check type checks meta. Files in bodies keep function bodies, the others
// keep declarations only; diagnostics are kept for files with bodies.
// full checks every file with bodies. The caller holds r.mu; check releases
// it while go list runs, before the type check.
func check(r *realm, meta *pkgMeta, src sourceFunc, bodies map[string]bool, full bool) *checked {
	return checkCtx(context.Background(), r, meta, src, bodies, full)
}

// checkCtx is check for the work of ctx: for background work no go
// command starts in a pause (goCmdCtx). When one was refused, c.paused is
// set: the caller keeps and publishes nothing of c.
func checkCtx(ctx context.Context, r *realm, meta *pkgMeta, src sourceFunc, bodies map[string]bool, full bool) *checked {
	ctx, refused := refusalScope(ctx)
	c := check1(ctx, r, meta, src, bodies, full)
	c.paused = refused() || ctx.Err() != nil
	return c
}

func check1(ctx context.Context, r *realm, meta *pkgMeta, src sourceFunc, bodies map[string]bool, full bool) *checked {
	if f := onCheck.Load(); f != nil {
		(*f)(len(meta.Files), true)
		defer (*f)(len(meta.Files), false)
	}
	t0 := time.Now()
	c := &checked{meta: meta, fset: token.NewFileSet(), files: map[string]*ast.File{}, bodies: map[string]bool{},
		diags: map[string][]diag{}, text: map[string][]byte{}}
	var files []*ast.File
	var imports []string
	for _, path := range meta.Files {
		if ctx.Err() != nil {
			return c
		}
		text, ok := src(path)
		if !ok {
			continue
		}
		body := full || bodies[path]
		mode := parser.ParseComments | parser.SkipObjectResolution
		if body {
			mode |= parser.AllErrors
		}
		af, err := parser.ParseFile(c.fset, path, text, mode)
		if af == nil {
			continue
		}
		if body {
			c.bodies[path] = true
			c.text[path] = text
			if el, ok := err.(scanner.ErrorList); ok {
				c.hasErr = true
				for _, e := range el {
					c.add(diagAt(path, e.Pos.Line, e.Pos.Column, text, e.Msg, "syntax"))
				}
			}
		} else {
			if err != nil {
				c.hasErr = true
			}
			stripBodies(af)
		}
		for _, is := range af.Imports {
			if p, err := strconv.Unquote(is.Path.Value); err == nil {
				if m, ok := meta.ImportMap[p]; ok {
					p = m
				}
				if i := strings.Index(p, " ["); i >= 0 {
					p = p[:i]
				}
				imports = append(imports, p)
			}
		}
		c.files[path] = af
		files = append(files, af)
	}
	slices.Sort(imports)
	tParse := time.Now()
	imports = slices.Compact(imports)
	if f := onParsed.Load(); f != nil {
		(*f)(meta)
	}
	if ctx.Err() != nil {
		return c
	}
	r.ensureUnlocked(ctx, meta.Dir, imports)
	if ctx.Err() != nil {
		return c
	}
	r.prefetchCtx(ctx, imports)
	if ctx.Err() != nil {
		return c
	}
	c.timing.list = time.Since(tParse)
	c.info = &types.Info{
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
		Scopes:     map[ast.Node]*types.Scope{},
		Implicits:  map[ast.Node]types.Object{},
		Instances:  map[*ast.Ident]types.Instance{},
	}
	if full {
		// Analyzers need every expression's type.
		c.info.Types = map[ast.Expr]types.TypeAndValue{}
		c.info.FileVersions = map[*ast.File]string{}
	}
	c.list, c.sizes = files, r.sizes
	conf := types.Config{
		Importer:    &importer{ctx: ctx, r: r, meta: meta, sources: map[string]bool{}},
		GoVersion:   meta.GoVersion,
		FakeImportC: true,
		Sizes:       r.sizes,
		Error: func(err error) {
			te, ok := err.(types.Error)
			if !ok {
				return
			}
			if !te.Soft {
				c.hasErr = true
			}
			p := te.Fset.PositionFor(te.Pos, false)
			if !c.bodies[p.Filename] {
				return
			}
			c.add(diagAt(p.Filename, p.Line, p.Column, c.text[p.Filename], te.Msg, "compiler"))
		},
	}
	tCheck := time.Now()
	c.pkg, _ = conf.Check(meta.Path, c.fset, files, c.info)
	if len(r.cached) > 0 && r.listed != nil {
		// The manifest keeps the new export cache entries.
		r.listed(r.cached)
		r.cached = nil
	}
	if !full {
		c.slim()
	}
	c.timing.check = time.Since(tCheck)
	c.timing.parse = tParse.Sub(t0)
	return c
}

func (c *checked) add(d diag) { c.diags[d.File] = append(c.diags[d.File], d) }

// slim drops what a check keeps of the files without bodies once the type
// check is done: their syntax trees and their entries in the type info.
// Queries only resolve identifiers in files with bodies (the open
// documents); objects of the other files keep their positions, and
// references to package-level objects come from the index. For a big
// package this is most of the heap of a check.
func (c *checked) slim() {
	if len(c.bodies) == len(c.files) {
		return
	}
	body := func(p token.Pos) bool {
		f := c.fset.File(p)
		return f != nil && c.bodies[f.Name()]
	}
	for path, af := range c.files {
		if c.bodies[path] {
			continue
		}
		// Names that file scopes declare (imports), for renameConflict.
		if fs := c.info.Scopes[af]; fs != nil {
			if c.fileNames == nil {
				c.fileNames = map[string]bool{}
			}
			for _, n := range fs.Names() {
				c.fileNames[n] = true
			}
		}
		delete(c.files, path)
	}
	c.list = nil
	c.info.Defs = keepIn(c.info.Defs, body)
	c.info.Uses = keepIn(c.info.Uses, body)
	c.info.Selections = keepIn(c.info.Selections, body)
	c.info.Scopes = keepIn(c.info.Scopes, body)
	c.info.Implicits = keepIn(c.info.Implicits, body)
	c.info.Instances = keepIn(c.info.Instances, body)
}

// keepIn returns the entries of m at positions where in holds, in a new map:
// a Go map does not shrink when entries are deleted.
func keepIn[K interface {
	comparable
	ast.Node
}, V any](m map[K]V, in func(token.Pos) bool) map[K]V {
	out := make(map[K]V, len(m)/2)
	for k, v := range m {
		if in(k.Pos()) {
			out[k] = v
		}
	}
	return out
}

// diagAt makes a diagnostic at a 1-based line and byte column; it covers
// the identifier or token that starts there.
func diagAt(file string, line, col int, text []byte, msg, source string) diag {
	d := diag{File: file, Line: max(line-1, 0), Col: max(col-1, 0), Msg: msg, Source: source}
	d.EndLine, d.EndCol = d.Line, d.Col
	if ls := lineAt(text, d.Line); ls != nil && d.Col < len(ls) {
		e := d.Col
		for e < len(ls) && isIdentByte(ls[e]) {
			e++
		}
		if e == d.Col {
			e++
		}
		d.EndCol = e
	}
	return d
}

func isIdentByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
}

// declHash hashes a file without its function bodies: an edit that keeps it
// keeps the package's declarations.
func declHash(path string, text []byte) string {
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, path, text, parser.SkipObjectResolution)
	h := sha256.New()
	if f == nil {
		h.Write(text)
	} else {
		tf := fset.File(f.Pos())
		last := 0
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil || !fd.Body.Rbrace.IsValid() {
				continue
			}
			a, b := tf.Offset(fd.Body.Lbrace), tf.Offset(fd.Body.Rbrace)+1
			if a < last || b > len(text) {
				continue
			}
			hashTokens(h, text[last:a])
			last = b
		}
		hashTokens(h, text[last:])
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// hashTokens hashes the tokens of src without comments and positions, so a
// comment or a blank line is not a change of declarations.
func hashTokens(h io.Writer, src []byte) {
	fset := token.NewFileSet()
	var sc scanner.Scanner
	sc.Init(fset.AddFile("", -1, len(src)), src, nil, 0)
	for {
		_, tok, lit := sc.Scan()
		if tok == token.EOF {
			return
		}
		if tok == token.SEMICOLON {
			lit = ""
		}
		fmt.Fprintf(h, "%d %s\x00", tok, lit)
	}
}
