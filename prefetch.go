package goplz

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
)

// srcNode is one dependency that prefetch checks from source. Nodes are
// in a flat table in dependency order: every dep of node i is below i.
type srcNode struct {
	path  string
	key   string  // source key, for the export cache
	deps  []int32 // indexes of the nodes that it imports
	pkg   *types.Package
	files []*token.File // its parsed files, removed from the realm's file set when pkg goes
	nerr  int32
	done  chan struct{}
}

// prefetchWorkers bounds the parallel source checks (tests set it).
// Each worker holds the syntax of a whole package: more workers raise the
// daemon's peak memory more than they cut the time.
var prefetchWorkers = min(runtime.GOMAXPROCS(0), 4)

// prefetch checks from source, in parallel, the dependencies of paths that
// have no export data and no export cache entry, and writes their export
// data to the cache. Without it the realm checks them one by one, under
// its lock, as the type check imports them. The caller holds r.mu.
func (r *realm) prefetch(paths []string) {
	if r.base != nil || r.overlay != "" || r.src != nil {
		return
	}
	var nodes []srcNode
	index := map[string]int32{} // node index, or -1: needs no source check
	var visit func(p string)
	visit = func(p string) {
		if _, ok := index[p]; ok || p == "unsafe" || p == "C" {
			return
		}
		index[p] = -1 // cycles, and packages that need no check
		if r.read[p] {
			return
		}
		l, ok := r.exports[p]
		if !ok || r.fromSource[p] {
			return
		}
		if l.Export == "" && l.Dir != "" && l.Error == "" {
			if f := r.cachedExport(p); f != "" {
				l.Export = f
				r.exports[p] = l
			}
		}
		for _, q := range l.Imports {
			visit(q)
		}
		if l.Export != "" || l.Dir == "" || l.Error != "" || len(l.GoFiles) == 0 {
			return
		}
		n := srcNode{path: p, key: r.srcKey(p), done: make(chan struct{})}
		for _, q := range l.Imports {
			// unsafe and C are never in index: a plain lookup reads 0,
			// and node 0 waited on itself.
			if i, ok := index[q]; ok && i >= 0 {
				n.deps = append(n.deps, i)
			}
		}
		index[p] = int32(len(nodes))
		nodes = append(nodes, n)
	}
	for _, p := range paths {
		visit(p)
	}
	if len(nodes) == 0 {
		return
	}
	var mu sync.Mutex // the realm's maps, while the workers run
	var next atomic.Int32
	var wg sync.WaitGroup
	for range min(prefetchWorkers, len(nodes)) {
		wg.Go(func() {
			// Nodes go out in order: the deps of a node went out before
			// it, so the lowest unfinished node can always finish.
			for {
				i := int(next.Add(1) - 1)
				if i >= len(nodes) {
					return
				}
				r.checkNode(nodes, i, index, &mu)
			}
		})
	}
	wg.Wait()
	sourceChecks.Add(int64(len(nodes)))
	// Keep only the packages that export data cannot give back: the nodes
	// the export cache did not take (they had errors) and the nodes they
	// import. A check reads the others back from the cache, lazily: a
	// source check builds every object of a package, and keeping them made
	// the daemon peak 80 MB higher on tuios.
	keep := make([]bool, len(nodes))
	var mark func(i int32)
	mark = func(i int32) {
		if keep[i] {
			return
		}
		keep[i] = true
		for _, d := range nodes[i].deps {
			mark(d)
		}
	}
	for i := range nodes {
		if nodes[i].pkg != nil && r.exports[nodes[i].path].Export == "" {
			mark(int32(i))
		}
	}
	for i := range nodes {
		n := &nodes[i]
		if n.pkg == nil || !keep[i] {
			for _, f := range n.files {
				r.fset.RemoveFile(f) // no package that stays has positions in it
			}
			continue
		}
		if old := r.pkgs[n.path]; old != nil && old != n.pkg {
			continue // other export data mentioned it already; those objects stay
		}
		r.pkgs[n.path] = n.pkg
		r.read[n.path] = true
	}
}

// checkNode checks node i from source, after its deps.
func (r *realm) checkNode(nodes []srcNode, i int, index map[string]int32, mu *sync.Mutex) {
	n := &nodes[i]
	defer close(n.done)
	for _, d := range n.deps {
		<-nodes[d].done
	}
	mu.Lock()
	l := r.exports[n.path]
	mu.Unlock()
	files := make([]*ast.File, 0, len(l.GoFiles))
	for _, f := range l.GoFiles {
		af, _ := parser.ParseFile(r.fset, filepath.Join(l.Dir, f), nil, parser.SkipObjectResolution)
		if af != nil {
			emptyBodies(af)
			files = append(files, af)
			n.files = append(n.files, r.fset.File(af.FileStart))
		}
	}
	imp := importerFunc(func(path string) (*types.Package, error) {
		if path == "unsafe" {
			return types.Unsafe, nil
		}
		if m, ok := l.ImportMap[path]; ok {
			path = m // as written to resolved: the standard library's vendored packages
		}
		// Only a dep waits: it is below i, so it gets a worker. A node at
		// or above i may wait for a worker that this one holds.
		if j, ok := index[path]; ok && j >= 0 && int(j) < i {
			<-nodes[j].done
			if p := nodes[j].pkg; p != nil {
				return p, nil
			}
		}
		mu.Lock()
		defer mu.Unlock()
		return r.load(l.Dir, path, map[string]bool{})
	})
	conf := types.Config{Importer: imp, Error: func(err error) {
		if softError(err) {
			return // imports used only in the emptied bodies
		}
		n.nerr++
		if f := onSourceError; f != nil {
			mu.Lock()
			f(n.path, err)
			mu.Unlock()
		}
	}, FakeImportC: true, Sizes: r.sizes, IgnoreFuncBodies: true}
	n.pkg, _ = conf.Check(n.path, r.fset, files, nil)
	if n.nerr != 0 || len(files) != len(l.GoFiles) || n.key == "" {
		return
	}
	if f := writeExportKey(n.key, r.fset, n.pkg); f != "" {
		mu.Lock()
		l := r.exports[n.path]
		l.Export = f
		r.exports[n.path] = l
		if r.cached == nil {
			r.cached = map[string]listed{}
		}
		r.cached[n.path] = l
		mu.Unlock()
	}
}

// emptyBodies empties the bodies of the functions of f. A check that
// ignores function bodies still needs a body for init and generic
// functions; an empty one does, and the syntax of the old one is garbage
// at once instead of when the package is done.
func emptyBodies(f *ast.File) {
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
			fd.Body = &ast.BlockStmt{Lbrace: fd.Body.Lbrace, Rbrace: fd.Body.Rbrace}
		}
	}
}

// softError reports a type error that leaves the type information
// correct, such as an import that only the emptied bodies used.
func softError(err error) bool {
	te, ok := err.(types.Error)
	return ok && te.Soft
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }
