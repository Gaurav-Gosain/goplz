package goplz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/tools/go/types/objectpath"
)

// sharedIndex is the part of Shared that serves queries across packages.
type sharedIndex struct {
	mu     sync.Mutex
	store  *segStore
	hasher *hasher
	graphs map[string]*graphEntry // by root and environment
	keys   map[*graph]*keys       // content keys, valid for generation gen
	gen    atomic.Uint64          // changes with every edit, save or file event
	// refresh holds the graphs (by root and environment) that peekGraph
	// reloads in the background; under mu.
	refresh map[string]bool
}

type graphEntry struct {
	g     *graph
	man   *manifest // nil while it is being written
	stale bool
	used  time.Time // the last request that got g; under sharedIndex.mu
	born  time.Time // when the load that made g began to read the files
}

// graphIdle is how long a graph that no request used stays in memory.
const graphIdle = 10 * time.Minute

// dropIdleGraphs drops the workspace graphs that no request used in idle,
// with their content keys and the file hashes that no remaining graph
// needs. A daemon serves many checkouts over a day: without this, every
// root it ever saw keeps its graph, manifest and file hashes. A dropped
// graph comes back from its manifest on disk. It reports whether it
// dropped any.
func (si *sharedIndex) dropIdleGraphs(idle time.Duration) bool {
	si.mu.Lock()
	n := len(si.graphs)
	maps.DeleteFunc(si.graphs, func(_ string, e *graphEntry) bool { return time.Since(e.used) > idle })
	if len(si.graphs) == n {
		si.mu.Unlock()
		return false
	}
	live := map[*graph]bool{}
	files := map[string]bool{}
	for _, e := range si.graphs {
		live[e.g] = true
		for f := range e.g.byFile {
			files[f] = true
		}
	}
	maps.DeleteFunc(si.keys, func(g *graph, _ *keys) bool { return !live[g] })
	si.mu.Unlock()
	si.hasher.mu.Lock()
	maps.DeleteFunc(si.hasher.files, func(p string, _ fileHash) bool { return !files[p] })
	si.hasher.mu.Unlock()
	return true
}

func (s *server) index() *sharedIndex { return s.cfg.Shared.idx }

// graphFor returns the workspace graph of the root of path.
func (s *server) graphFor(path string) (*graph, error) {
	root := s.roots[path]
	if root == "" {
		meta, err := s.metaFor(path)
		dir := ""
		if err == nil {
			dir = meta.Dir
		} else {
			dir = dirOf(path)
		}
		root = s.rootOf(dir)
		s.roots[path] = root
	}
	end := s.progress("Loading the workspace", root)
	defer end()
	return s.graphAt(root, s.overlayFile(), s.dirtyDocs())
}

// peekGraph returns the workspace graph of path when it is in memory and
// current, or nil. Then it reloads the graph in the background: requests
// that run as the user types (completion, code actions) never wait for go
// list.
func (s *server) peekGraph(path string) *graph {
	root := s.roots[path]
	if root == "" {
		root = s.rootOf(dirOf(path))
	}
	si := s.index()
	k := root + "\x00" + envKey(s.cfg.Env)
	si.mu.Lock()
	if e := si.graphs[k]; e != nil && !e.stale {
		e.used = time.Now()
		si.mu.Unlock()
		return e.g
	}
	busy := si.refresh[k] || s.noBackground() // no refresh in a heap pause
	if !busy {
		if si.refresh == nil {
			si.refresh = map[string]bool{}
		}
		si.refresh[k] = true
	}
	si.mu.Unlock()
	if busy {
		return nil
	}
	overlay, dirty := s.overlayFile(), s.dirtyDocs()
	saves.Go(func() { // it writes the manifest: saves owns it
		defer s.guard("graph refresh of " + root)
		defer func() {
			si.mu.Lock()
			delete(si.refresh, k)
			si.mu.Unlock()
		}()
		if _, err := s.graphAtBg(root, overlay, dirty, true); err != nil && !errors.Is(err, errPaused) {
			s.cfg.Log("graph of %s: %v", root, err)
		}
	})
	return nil
}

// graphAt returns the workspace graph of root: from memory, from a valid
// manifest, or from go list (with overlay, the unsaved documents). It uses
// no session state, so callers may run it without the session lock.
func (s *server) graphAt(root, overlay string, dirty map[string][]byte) (*graph, error) {
	return s.graphAtBg(root, overlay, dirty, false)
}

// graphAtBg is graphAt; for background work (bg) it returns errPaused in
// place of a go list while the daemon is paused.
func (s *server) graphAtBg(root, overlay string, dirty map[string][]byte, bg bool) (*graph, error) {
	return s.graphAtCtx(s.goCtx(bg), root, overlay, dirty, bg)
}

// graphAtCtx is graphAtBg with ctx for any go list it starts.
func (s *server) graphAtCtx(ctx context.Context, root, overlay string, dirty map[string][]byte, bg bool) (*graph, error) {
	si := s.index()
	k := root + "\x00" + envKey(s.cfg.Env)
	si.mu.Lock()
	e := si.graphs[k]
	if e != nil && !e.stale {
		e.used = time.Now()
		si.mu.Unlock()
		return e.g, nil
	}
	si.mu.Unlock()
	if g := s.cheapGraph(root, dirty); g != nil {
		return g, nil
	}
	if ctx.Err() != nil {
		return nil, errStopped
	}
	if bg && s.noBackground() {
		return nil, errPaused
	}
	env := envKey(s.cfg.Env)
	born := time.Now()
	g, err := loadGraphCtx(ctx, s.cfg.Env, root, overlay)
	if err != nil {
		return nil, err
	}
	ent := &graphEntry{g: g, used: time.Now(), born: born}
	si.mu.Lock()
	si.graphs[k] = ent
	si.mu.Unlock()
	if overlay == "" {
		// The manifest records the files on disk: only a graph without
		// unsaved documents matches it.
		saves.Go(func() { // a write to the cache: saves owns it
			defer s.guard("manifest of " + root)
			if f := beforeManifestSave; f != nil {
				f()
			}
			nm := newManifest(g, env, si.hasher)
			// Export listings that realms of this root made before the
			// manifest existed.
			for _, r := range s.cfg.Shared.realmsOf(root, env) {
				r.mu.Lock()
				ls := maps.Clone(r.exports)
				r.mu.Unlock()
				nm.recordExports(g, &keys{g: g, h: si.hasher, env: env, memo: map[string]string{}}, ls)
			}
			if err := nm.save(); err != nil {
				s.cfg.Log("manifest: %v", err)
			}
			si.mu.Lock()
			if si.graphs[k] == ent {
				ent.man = nm
			}
			si.mu.Unlock()
		})
	}
	return g, nil
}

// beforeManifestSave, when set, runs before the manifest of a new graph
// is made and saved (tests).
var beforeManifestSave func()

// cheapGraph returns the graph of root when it costs no go list: the graph
// in memory, or one from a manifest whose stamps hold.
func (s *server) cheapGraph(root string, dirty map[string][]byte) *graph {
	si := s.index()
	env := envKey(s.cfg.Env)
	k := root + "\x00" + env
	si.mu.Lock()
	e := si.graphs[k]
	if e != nil && !e.stale {
		e.used = time.Now()
		si.mu.Unlock()
		return e.g
	}
	si.mu.Unlock()
	var m *manifest
	if e != nil {
		m = e.man
	} else {
		m = loadManifest(root, env)
	}
	if m == nil {
		return nil
	}
	born := time.Now() // the check of the manifest reads the files
	ok, changed := m.valid(si.hasher)
	if !ok || !m.headsMatch(dirty) {
		return nil
	}
	g := m.graph()
	if e != nil && e.man == m {
		g = e.g
	}
	si.mu.Lock()
	si.graphs[k] = &graphEntry{g: g, man: m, used: time.Now(), born: born}
	si.mu.Unlock()
	if changed {
		m.saveLater()
	}
	return g
}

// metaFromGraph returns the package variant of g that checks path: the
// plain package for a file of the package, the test variant for a test
// file.
func metaFromGraph(g *graph, path string) *pkgMeta {
	if g == nil {
		return nil
	}
	test := strings.HasSuffix(path, "_test.go")
	for _, id := range g.byFile[path] {
		w := g.pkgs[id]
		if w == nil || !w.main {
			continue
		}
		if strings.Contains(id, " [") == test {
			return w.meta
		}
	}
	return nil
}

func (s *server) staleGraphs() {
	si := s.index()
	si.gen.Add(1)
	si.mu.Lock()
	for _, e := range si.graphs {
		e.stale = true
	}
	si.mu.Unlock()
}

func (s *server) dirtyDocs() map[string][]byte {
	dirty := map[string][]byte{}
	for path, d := range s.docs {
		if b, err := os.ReadFile(path); err != nil || string(b) != string(d.text) {
			dirty[path] = d.text
		}
	}
	return dirty
}

// reading holds the segment store for a query: mapped segments stay
// mapped until the returned function runs.
func (s *server) reading() func() {
	st := s.index().store
	st.use.RLock()
	return func() {
		st.use.RUnlock()
		go st.release()
	}
}

// keysFor returns the content keys of g's packages for the current files,
// kept until a document or a file changes.
func (s *server) keysFor(g *graph) *keys {
	si := s.index()
	gen := si.gen.Load()
	si.mu.Lock()
	defer si.mu.Unlock()
	if k := si.keys[g]; k != nil && k.gen == gen {
		return k
	}
	for og, k := range si.keys {
		if k.gen != gen {
			delete(si.keys, og)
		}
	}
	k := &keys{g: g, h: si.hasher, env: envKey(s.cfg.Env), overlay: s.dirtyDocs(), memo: map[string]string{}, gen: gen}
	si.keys[g] = k
	return k
}

// indexes returns the segments of packages, from the store or written by
// index workers. The caller holds reading.
//
// With full, every package is checked with its bodies; without it, packages
// outside the workspace are checked without bodies (types, symbols and
// declarations only), which is what implementations need.
func (s *server) indexes(g *graph, ids []string, full bool) (map[string]pkgSeg, error) {
	si := s.index()
	ks := s.keysFor(g)
	out := map[string]pkgSeg{}
	var missing []*pkgMeta
	declOnly := map[string]bool{}
	keyOf := map[string]string{}
	for _, id := range ids {
		w := g.pkgs[id]
		if w == nil {
			continue
		}
		ks.mu.Lock()
		k := ks.of(id)
		ks.mu.Unlock()
		if !w.main {
			if full {
				k += "-full"
			} else {
				k += "-decl"
			}
		}
		keyOf[id] = k
		if sg, ok := si.store.get(k); ok {
			out[id] = pkgSeg{sg, w.meta.Dir}
			continue
		}
		missing = append(missing, w.meta)
		if !w.main && !full {
			declOnly[id] = true
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	start := time.Now()
	overlays := map[string]string{}
	for p, b := range ks.overlay {
		overlays[p] = string(b)
	}
	run := s.cfg.Indexer
	if run == nil {
		run = InProcessIndexer
	}
	// Up to two workers, each with its own share of the packages.
	parts := [][]*pkgMeta{missing}
	if len(missing) > 8 {
		h := len(missing) / 2
		parts = [][]*pkgMeta{missing[:h], missing[h:]}
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for _, part := range parts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer s.guard("index")
			res, err := run(IndexRequest{Env: s.cfg.Env, Overlays: overlays, Pkgs: part, DeclOnly: declOnly, Store: si.store.dir, Keys: keyOf})
			mu.Lock()
			defer mu.Unlock()
			if err != nil && firstErr == nil {
				firstErr = err
			}
			for _, idx := range res {
				k := keyOf[idx.Package]
				w := g.pkgs[idx.Package]
				if k == "" || w == nil {
					continue
				}
				if idx.Stored {
					if sg, ok := si.store.get(k); ok {
						out[idx.Package] = pkgSeg{sg, w.meta.Dir}
						continue
					}
					if firstErr == nil {
						firstErr = fmt.Errorf("the segment of %s is missing after the worker wrote it", idx.Package)
					}
					continue
				}
				// The worker could not write it: keep it on the heap.
				if sg, err := si.store.adopt(k, encodeSegment(idx, w.meta.Dir)); err == nil {
					out[idx.Package] = pkgSeg{sg, w.meta.Dir}
				}
			}
		}()
	}
	wg.Wait()
	go si.store.trim()
	s.cfg.Log("indexed %d packages in %v", len(missing), time.Since(start))
	return out, firstErr
}

// InProcessIndexer runs RunIndex in this process (tests).
func InProcessIndexer(req IndexRequest) ([]*Index, error) {
	pr, pw := newPipe()
	go func() { pw.CloseWithError(RunIndex(req, pw)) }()
	return decodeIndexes(pr)
}

// locs converts index references to locations.
type locBuilder struct {
	s     *server
	texts map[string][]byte
	seen  map[locKey]bool
	out   []location
}

type locKey struct {
	file      string
	line, col int
}

// add adds a location in bytes; it reads the file to convert columns.
func (b *locBuilder) add(file string, line, col, n int) {
	text, ok := b.texts[file]
	if !ok {
		text, _ = b.s.source(file)
		b.texts[file] = text
	}
	r := rangeOf(text, line, col, line, col+n)
	b.addU(file, line, r.Start.Character, r.End.Character-r.Start.Character)
}

// addU adds a location in UTF-16 units, as segments store them.
func (b *locBuilder) addU(file string, line, ucol, ulen int) {
	k := locKey{file, line, ucol}
	if b.seen[k] {
		return
	}
	b.seen[k] = true
	b.out = append(b.out, location{URI: pathURI(file), Range: lspRange{Start: lspPos{line, ucol}, End: lspPos{line, ucol + ulen}}})
}

// addRef adds a segment reference.
func (b *locBuilder) addRef(g pkgSeg, r segRef) {
	b.addU(g.file(r.F), r.L, r.U, r.UN)
}

func (b *locBuilder) result() []location {
	sort.Slice(b.out, func(i, j int) bool {
		x, y := b.out[i], b.out[j]
		if x.URI != y.URI {
			return x.URI < y.URI
		}
		if x.Range.Start.Line != y.Range.Start.Line {
			return x.Range.Start.Line < y.Range.Start.Line
		}
		return x.Range.Start.Character < y.Range.Start.Character
	})
	return b.out
}

func newLocs(s *server) *locBuilder {
	return &locBuilder{s: s, texts: map[string][]byte{}, seen: map[locKey]bool{}, out: []location{}}
}

// localRefs adds the references to a local object (or a package name) in
// the checked files of c.
func localRefs(c *checked, obj types.Object, includeDecl bool, b *locBuilder) {
	visit := func(m map[*ast.Ident]types.Object, decl bool) {
		for id, o := range m {
			if o == obj && (includeDecl || !decl) {
				p := c.fset.PositionFor(id.Pos(), false)
				b.add(p.Filename, p.Line-1, p.Column-1, len(id.Name))
			}
		}
	}
	visit(c.info.Defs, true)
	visit(c.info.Uses, false)
}

// scopeIDs returns the packages that may refer to obj.
func scopeIDs(g *graph, obj types.Object) []string {
	path := obj.Pkg().Path()
	if obj.Exported() {
		return g.closure(path)
	}
	return slices.Clone(g.byPath[path])
}

// mainOnly keeps the workspace packages of ids.
func mainOnly(g *graph, ids []string) []string {
	var out []string
	for _, id := range ids {
		if w := g.pkgs[id]; w != nil && w.main {
			out = append(out, id)
		}
	}
	return out
}

func (s *server) refsOf(g *graph, keysWanted []string, ids []string, includeDecl bool, b *locBuilder) error {
	idxs, err := s.indexes(g, ids, true)
	for _, sg := range idxs {
		for _, k := range keysWanted {
			first, n := sg.refs(k)
			for i := first; i < first+n; i++ {
				r := sg.ref(i)
				if r.D && !includeDecl {
					continue
				}
				b.addRef(sg, r)
			}
		}
	}
	return err
}

func (s *server) references(path string, pos lspPos, includeDecl bool) (any, error) {
	c, _, obj, err := s.objectAt(path, pos)
	if err != nil || obj == nil {
		return nil, err
	}
	b := newLocs(s)
	var enc objectpath.Encoder
	k := objKey(&enc, obj)
	if k == "" {
		localRefs(c, obj, includeDecl, b)
		return b.result(), nil
	}
	g, err := s.refGraph(path)
	if err != nil {
		return nil, err
	}
	defer s.reading()()
	if err := s.refsOf(g, []string{k}, scopeIDs(g, obj), includeDecl, b); err != nil {
		return nil, fmt.Errorf("references are incomplete: %v", err)
	}
	if isMethod(obj) {
		// As gopls does: a method's references include the uses, not the
		// declarations, of the methods on the other side of the implements
		// relation (calls through an interface, or of its implementations).
		ps, _, err := s.partners(g, obj)
		if err != nil {
			return nil, fmt.Errorf("references are incomplete: %v", err)
		}
		var ids []string
		for _, p := range ps {
			if pkg, _, ok := cutKey(p); ok {
				ids = append(ids, g.closure(pkg)...)
			}
		}
		slices.Sort(ids)
		ids = slices.Compact(ids)
		if err := s.refsOf(g, ps, ids, false, b); err != nil {
			return nil, fmt.Errorf("references are incomplete: %v", err)
		}
	}
	return b.result(), nil
}

// ----- implementations -----

type methodReq map[string]string // name -> signature

func methodsOf(t types.Type) (methodReq, bool) {
	named, ok := t.(*types.Named)
	if !ok {
		return nil, false
	}
	m := methodReq{}
	if it, ok := named.Underlying().(*types.Interface); ok {
		for i := range it.NumMethods() {
			f := it.Method(i)
			m[f.Name()] = sigOf(f)
		}
		return m, true
	}
	ms := types.NewMethodSet(types.NewPointer(named))
	for i := range ms.Len() {
		f := ms.At(i).Obj().(*types.Func)
		m[f.Name()] = sigOf(f)
	}
	return m, false
}

// covers reports whether the method set of t has every method of want.
func covers(t segType, want methodReq) bool {
	if len(want) == 0 {
		return false
	}
	n := 0
	for j := range t.n {
		name, sig, _ := t.method(j)
		if w, ok := want[string(name)]; ok && w == string(sig) {
			n++
		}
	}
	return n == len(want)
}

// coveredBy reports whether every method of the interface t is in have.
func coveredBy(t segType, have methodReq) bool {
	if t.n == 0 {
		return false
	}
	for j := range t.n {
		name, sig, _ := t.method(j)
		if w, ok := have[string(name)]; !ok || w != string(sig) {
			return false
		}
	}
	return true
}

// partners finds the types (and methods) on the other side of the
// implements relation from obj: implementations of an interface, or the
// interfaces of a concrete type. It returns the object keys of the
// matching types, or of their methods named like obj when obj is a method.
func (s *server) partners(g *graph, obj types.Object) ([]string, map[string]pkgSeg, error) {
	var t types.Type
	method := ""
	switch o := obj.(type) {
	case *types.TypeName:
		t = types.Unalias(o.Type())
	case *types.Func:
		sig := o.Type().(*types.Signature)
		if sig.Recv() == nil {
			return nil, nil, nil
		}
		t = types.Unalias(sig.Recv().Type())
		if p, ok := t.(*types.Pointer); ok {
			t = types.Unalias(p.Elem())
		}
		if _, ok := t.(*types.Interface); ok {
			// A method of an unnamed interface: find its named type.
			return nil, nil, nil
		}
		method = o.Name()
	default:
		return nil, nil, nil
	}
	want, iface := methodsOf(t)
	if want == nil {
		return nil, nil, nil
	}
	var enc objectpath.Encoder
	self := ""
	if named, ok := t.(*types.Named); ok {
		self = objKey(&enc, named.Obj())
	}
	ids := make([]string, 0, len(g.pkgs))
	for id := range g.pkgs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	idxs, err := s.indexes(g, ids, false)
	var out []string
	seen := map[string]bool{}
	for _, sg := range idxs {
		for i := range sg.n[secTypes] {
			tr := sg.typ(i)
			if string(tr.Key) == self || (tr.Iface && tr.n == 0) {
				continue // the type itself, or an empty interface
			}
			ok := false
			switch {
			case iface && tr.Iface:
				// As gopls: interfaces that extend it or that it extends.
				ok = covers(tr, want) || coveredBy(tr, want)
			case iface:
				ok = covers(tr, want)
			case tr.Iface:
				ok = coveredBy(tr, want)
			}
			if !ok {
				continue
			}
			k := string(tr.Key)
			if method != "" {
				k = ""
				for j := range tr.n {
					if name, _, mk := tr.method(j); string(name) == method {
						k = string(mk)
					}
				}
			}
			if k != "" && !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out, idxs, err
}

func (s *server) implementation(path string, pos lspPos) (any, error) {
	_, _, obj, err := s.objectAt(path, pos)
	if err != nil || obj == nil {
		return nil, err
	}
	g, err := s.graphFor(path)
	if err != nil {
		return nil, err
	}
	defer s.reading()()
	ks, idxs, err := s.partners(g, obj)
	b := newLocs(s)
	for _, sg := range idxs {
		for _, k := range ks {
			if r, ok := sg.decl(k); ok {
				b.addRef(sg, r)
			}
		}
	}
	if err != nil {
		return b.result(), fmt.Errorf("implementations are incomplete: %v", err)
	}
	return b.result(), nil
}

// ----- rename -----

type textEdit struct {
	Range   lspRange `json:"range"`
	NewText string   `json:"newText"`
}

func (s *server) rename(path string, pos lspPos, newName string) (any, error) {
	if !token.IsIdentifier(newName) {
		return nil, fmt.Errorf("%q is not a valid identifier", newName)
	}
	c, id, obj, err := s.objectAt(path, pos)
	if err != nil {
		return nil, err
	}
	if id == nil {
		_, obj = docIdentAt(c, path, pos)
	}
	if obj == nil {
		return nil, fmt.Errorf("no identifier at this position")
	}
	if obj.Pkg() == nil {
		return nil, fmt.Errorf("cannot rename the predeclared %s", obj.Name())
	}
	if _, ok := obj.(*types.PkgName); ok {
		return nil, fmt.Errorf("renaming an import is not supported yet")
	}
	if obj.Name() == newName {
		return map[string]any{"changes": map[string][]textEdit{}}, nil
	}
	if err := renameConflict(c, obj, newName); err != nil {
		return nil, err
	}
	b := newLocs(s)
	var enc objectpath.Encoder
	k := objKey(&enc, obj)
	if k == "" {
		localRefs(c, obj, true, b)
	} else {
		g, err := s.graphFor(path)
		if err != nil {
			return nil, err
		}
		inWS := false
		for _, id := range g.byPath[obj.Pkg().Path()] {
			if w := g.pkgs[id]; w != nil && w.main {
				inWS = true
			}
		}
		if !inWS {
			return nil, fmt.Errorf("cannot rename %s: package %s is outside the workspace. You can rename only the names that the workspace declares", obj.Name(), obj.Pkg().Path())
		}
		defer s.reading()()
		wanted := []string{k}
		ids := mainOnly(g, scopeIDs(g, obj))
		if fn, ok := obj.(*types.Func); ok && fn.Type().(*types.Signature).Recv() != nil {
			// Methods that implement or are implemented by this one are renamed with it.
			ps, _, err := s.partners(g, obj)
			if err != nil {
				return nil, fmt.Errorf("rename needs every implementation: %v", err)
			}
			wanted = append(wanted, ps...)
			for _, p := range ps {
				if pkg, _, ok := cutKey(p); ok {
					ids = append(ids, mainOnly(g, g.closure(pkg))...)
				}
			}
			slices.Sort(ids)
			ids = slices.Compact(ids)
		}
		if err := s.refsOf(g, wanted, ids, true, b); err != nil {
			return nil, fmt.Errorf("rename needs every reference: %v", err)
		}
	}
	s.docWords(c, obj, b)
	changes := map[string][]textEdit{}
	for _, l := range b.result() {
		changes[l.URI] = append(changes[l.URI], textEdit{Range: l.Range, NewText: newName})
	}
	return map[string]any{"changes": changes}, nil
}

// docWords adds the whole-word occurrences of obj's name in the doc
// comment of its declaration, which gopls renames too.
func (s *server) docWords(c *checked, obj types.Object, b *locBuilder) {
	var doc *ast.CommentGroup
	switch n := s.declNode(c, obj).(type) {
	case *ast.FuncDecl:
		doc = n.Doc
	case *ast.TypeSpec:
		doc = n.Doc
	case *ast.ValueSpec:
		doc = n.Doc
	case *ast.Field:
		doc = n.Doc
	}
	if doc == nil && obj.Pkg() != nil {
		// A lone spec's doc comment belongs to its GenDecl.
		if p, ok := s.position(c, obj); ok {
			if af, fset := s.declFile(c, obj, p); af != nil {
				for _, d := range af.Decls {
					if gd, ok := d.(*ast.GenDecl); ok && len(gd.Specs) == 1 && gd.Doc != nil {
						q := fset.PositionFor(gd.Specs[0].Pos(), false)
						if q.Line == p.Line {
							doc = gd.Doc
						}
					}
				}
			}
		}
	}
	if doc == nil {
		return
	}
	p, _ := s.position(c, obj)
	_, fset := s.declFile(c, obj, p)
	name := obj.Name()
	for _, cm := range doc.List {
		text := cm.Text
		for i := 0; ; {
			j := strings.Index(text[i:], name)
			if j < 0 {
				break
			}
			at := i + j
			end := at + len(name)
			if (at == 0 || !isIdentByte(text[at-1])) && (end == len(text) || !isIdentByte(text[end])) {
				q := fset.PositionFor(cm.Pos(), false)
				b.add(q.Filename, q.Line-1, q.Column-1+at, len(name))
			}
			i = end
		}
	}
}

func cutKey(k string) (pkg, path string, ok bool) {
	for i := range len(k) {
		if k[i] == ' ' {
			return k[:i], k[i+1:], true
		}
	}
	return "", "", false
}

// renameConflict reports a declaration that the new name would collide
// with or be shadowed by in obj's own scope.
func renameConflict(c *checked, obj types.Object, newName string) error {
	if v, ok := obj.(*types.Var); ok && v.IsField() || isMethod(obj) {
		recv := recvOf(c, obj)
		if recv != nil {
			if o, _, _ := types.LookupFieldOrMethod(recv, true, obj.Pkg(), newName); o != nil {
				return fmt.Errorf("renaming %s to %s conflicts with %s", obj.Name(), newName, types.ObjectString(o, nil))
			}
		}
		return nil
	}
	if sc := obj.Parent(); sc != nil {
		if o := sc.Lookup(newName); o != nil {
			return fmt.Errorf("renaming %s to %s conflicts with %s", obj.Name(), newName, types.ObjectString(o, nil))
		}
		if sc == obj.Pkg().Scope() {
			conflict := c.fileNames[newName]
			for _, f := range c.files {
				if fs := c.info.Scopes[f]; fs != nil && fs.Lookup(newName) != nil {
					conflict = true
				}
			}
			if conflict {
				return fmt.Errorf("renaming %s to %s conflicts with an import of that name", obj.Name(), newName)
			}
		}
	}
	return nil
}

func isMethod(obj types.Object) bool {
	fn, ok := obj.(*types.Func)
	return ok && fn.Type().(*types.Signature).Recv() != nil
}

// recvOf returns the type that has obj as a field or method.
func recvOf(c *checked, obj types.Object) types.Type {
	if fn, ok := obj.(*types.Func); ok {
		return fn.Type().(*types.Signature).Recv().Type()
	}
	for _, sel := range c.info.Selections {
		if sel.Obj() == obj {
			return sel.Recv()
		}
	}
	// A field declaration: find its struct among the package's types.
	for _, name := range obj.Pkg().Scope().Names() {
		if tn, ok := obj.Pkg().Scope().Lookup(name).(*types.TypeName); ok {
			if st, ok := tn.Type().Underlying().(*types.Struct); ok {
				for i := range st.NumFields() {
					if st.Field(i) == obj {
						return tn.Type()
					}
				}
			}
		}
	}
	return nil
}

func dirOf(path string) string { return filepath.Dir(path) }

func newPipe() (*io.PipeReader, *io.PipeWriter) { return io.Pipe() }

func decodeIndexes(r io.Reader) ([]*Index, error) {
	var out []*Index
	dec := json.NewDecoder(r)
	for {
		idx := new(Index)
		if err := dec.Decode(idx); err != nil {
			if err == io.EOF {
				return out, nil
			}
			return out, err
		}
		out = append(out, idx)
	}
}

// ExecIndexer returns an Indexer that runs argv as a child process speaking
// ServeIndex.
// indexStall is how long an index worker may write nothing before it is
// stopped. A var for tests.
var indexStall = 10 * time.Minute

// progressReader records the time of the last read that returned data.
type progressReader struct {
	r    io.Reader
	last atomic.Int64
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.last.Store(time.Now().UnixNano())
	}
	return n, err
}

func ExecIndexer(argv []string) func(IndexRequest) ([]*Index, error) {
	return func(req IndexRequest) ([]*Index, error) {
		cmd := exec.Command(argv[0], argv[1:]...)
		setPgid(cmd)
		in, _ := json.Marshal(req)
		cmd.Stdin = bytes.NewReader(in)
		// The worker's stderr also goes to the daemon's: a stack dump of a
		// worker that hangs must outlive the daemon.
		var errb bytes.Buffer
		cmd.Stderr = io.MultiWriter(&errb, os.Stderr)
		cmd.Env = slices.Clone(req.Env)
		out, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		// A worker that writes no index for indexStall dumps its stacks
		// (SIGQUIT) and ends: the request that waits on it holds the
		// session, and without this a hung worker hung the session for good.
		pr := &progressReader{r: out}
		pr.last.Store(time.Now().UnixNano())
		stall := indexStall
		stop := make(chan struct{})
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			t := time.NewTicker(stall / 4)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					if time.Since(time.Unix(0, pr.last.Load())) > stall {
						_ = signalProcGroup(cmd.Process, dumpSignal)
						timer := time.NewTimer(5 * time.Second)
						select {
						case <-stop:
							timer.Stop()
						case <-timer.C:
							_ = killProcGroup(cmd.Process)
						}
						return
					}
				}
			}
		}()
		idxs, derr := decodeIndexes(pr)
		err = cmd.Wait()
		close(stop)
		<-watchDone
		if err != nil {
			e := errb.String()
			if len(e) > 4000 {
				e = e[:4000]
			}
			return idxs, fmt.Errorf("index worker: %w: %s", err, e)
		}
		return idxs, derr
	}
}

// refGraph is the graph that references to an object declared in path are
// searched in. For a file outside the workspace (the standard library, the
// module cache) it is the workspace graph, as for a call hierarchy item
// there: the graph of the file itself has none of the workspace packages.
func (s *server) refGraph(path string) (*graph, error) {
	if s.wsRoot != "" {
		if rel, err := filepath.Rel(s.wsRoot, path); err == nil && (rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			root := s.rootOf(s.wsRoot)
			return s.graphAt(root, s.overlayFile(), s.dirtyDocs())
		}
	}
	return s.graphFor(path)
}
