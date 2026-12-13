package goplz

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A manifest is a workspace graph saved with the stamps it depends on. A
// daemon that starts on a workspace with a valid manifest serves from it
// without running go list: it checks the stamps (go.mod, go.sum, go.work,
// every directory and Go file of the workspace modules) and, for a file
// whose stamp changed, its header (package clause, build constraints,
// imports). Only a change there makes the graph stale.
type manifest struct {
	mu     sync.Mutex // held by valid and save
	Format int
	Root   string
	Env    string
	Pkgs   []manPkg
	Stamps map[string]int64   // module files: size and mtime, -1 when missing
	Dirs   map[string]manDir  // directories of the workspace modules
	Files  map[string]manFile // Go files of workspace packages
	// Exports is the export listing of the shared realm, by import path,
	// with the content key of the package when it was listed: an entry is
	// used only while the key holds, so no go list runs at start.
	Exports map[string]manExport
}

type manExport struct {
	Key string
	L   listed
}

const manifestFormat = 3

type manPkg struct {
	Meta    pkgMeta
	Imports []string
	Main    bool
	Ext     string
}

type manDir struct {
	MTime int64
	Names []string // Go files and subdirectories, sorted
}

type manFile struct {
	Size, MTime int64
	Sum         string // content hash, as the hasher computes it
	Head        string // hash of the package clause, build constraints and imports
}

func manifestPath(root, env string) string {
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.TempDir()
	}
	h := sha256.Sum256([]byte(root + "\x00" + env))
	return filepath.Join(base, "goplz", fmt.Sprintf("manifest-%d", manifestFormat), hex.EncodeToString(h[:16])+".json")
}

// goBinary returns the go command the server runs, with links resolved.
func goBinary() string {
	p, err := exec.LookPath("go")
	if err != nil {
		return ""
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	return p
}

func stampOf(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return fi.ModTime().UnixNano() ^ fi.Size()<<40
}

// headOf hashes what decides a file's place in the graph.
func headOf(path string, text []byte) string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, text, parser.ImportsOnly|parser.ParseComments)
	h := sha256.New()
	if f == nil {
		fmt.Fprintf(h, "unparsable %v", err)
	} else {
		fmt.Fprintf(h, "package %s\x00", f.Name.Name)
		for _, cg := range f.Comments {
			if cg.Pos() >= f.Package {
				break
			}
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//go:build") || strings.HasPrefix(c.Text, "// +build") {
					fmt.Fprintf(h, "%s\x00", c.Text)
				}
			}
		}
		for _, is := range f.Imports {
			fmt.Fprintf(h, "i %s\x00", is.Path.Value)
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// moduleRoots returns the directories of the workspace modules of g.
func (g *graph) moduleRoots() []string {
	set := map[string]bool{g.root: true}
	for _, w := range g.pkgs {
		if w.main && w.meta.Root != "" {
			set[w.meta.Root] = true
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// dirNames lists the Go files and the subdirectories of dir that the go
// command looks at.
func dirNames(dir string) ([]string, []string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	var names, subs []string
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() {
			if n == "testdata" || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") {
				continue
			}
			names = append(names, n+"/")
			subs = append(subs, filepath.Join(dir, n))
		} else if strings.HasSuffix(n, ".go") {
			names = append(names, n)
		}
	}
	return names, subs, nil
}

// newManifest records g with the stamps it depends on.
func newManifest(g *graph, env string, h *hasher) *manifest {
	m := &manifest{Format: manifestFormat, Root: g.root, Env: env, Stamps: map[string]int64{},
		Dirs: map[string]manDir{}, Files: map[string]manFile{}, Exports: map[string]manExport{}}
	for _, id := range slices.Sorted(maps.Keys(g.pkgs)) {
		w := g.pkgs[id]
		m.Pkgs = append(m.Pkgs, manPkg{Meta: *w.meta, Imports: w.imports, Main: w.main, Ext: w.ext})
		if !w.main {
			continue
		}
		for _, f := range w.meta.Files {
			if _, ok := m.Files[f]; ok {
				continue
			}
			fi, err := os.Stat(f)
			if err != nil {
				continue
			}
			text, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			m.Files[f] = manFile{Size: fi.Size(), MTime: fi.ModTime().UnixNano(), Sum: h.file(f, nil), Head: headOf(f, text)}
		}
	}
	if gobin := goBinary(); gobin != "" {
		// A new toolchain changes the standard library and export data.
		m.Stamps[gobin] = stampOf(gobin)
	}
	for _, r := range g.moduleRoots() {
		for _, n := range []string{"go.mod", "go.sum", "go.work", "go.work.sum"} {
			m.Stamps[filepath.Join(r, n)] = stampOf(filepath.Join(r, n))
		}
		var walk func(dir string, top bool)
		walk = func(dir string, top bool) {
			fi, err := os.Stat(dir)
			if err != nil {
				return
			}
			if !top {
				if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
					return // a nested module: not in this module's ./...
				}
			}
			names, subs, err := dirNames(dir)
			if err != nil {
				return
			}
			m.Dirs[dir] = manDir{MTime: fi.ModTime().UnixNano(), Names: names}
			for _, s := range subs {
				walk(s, false)
			}
		}
		walk(r, true)
	}
	return m
}

// graph rebuilds the workspace graph of m.
func (m *manifest) graph() *graph {
	g := &graph{root: m.Root, pkgs: map[string]*wsPkg{}, rdeps: map[string][]string{}, byPath: map[string][]string{}}
	for i := range m.Pkgs {
		p := &m.Pkgs[i]
		meta := p.Meta
		w := &wsPkg{meta: &meta, imports: p.Imports, main: p.Main, ext: p.Ext}
		g.pkgs[meta.ID] = w
		g.byPath[meta.Path] = append(g.byPath[meta.Path], meta.ID)
	}
	g.link()
	return g
}

// valid checks the stamps of m. It updates the stamps of files and
// directories that changed in a way that leaves the graph as it is, and
// reports whether m still describes the workspace and whether it changed.
func (m *manifest) valid(h *hasher) (ok, changed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ok = m.check(h, &changed)
	return ok, changed
}

func (m *manifest) check(h *hasher, changed *bool) bool {
	for p, st := range m.Stamps {
		if stampOf(p) != st {
			return false
		}
	}
	for dir, d := range m.Dirs {
		fi, err := os.Stat(dir)
		if err != nil {
			return false
		}
		if fi.ModTime().UnixNano() == d.MTime {
			continue
		}
		names, _, err := dirNames(dir)
		if err != nil || !slices.Equal(names, d.Names) {
			return false // a file or directory came or went
		}
		d.MTime = fi.ModTime().UnixNano()
		m.Dirs[dir] = d
		*changed = true
	}
	for f, mf := range m.Files {
		fi, err := os.Stat(f)
		if err != nil {
			return false
		}
		if fi.Size() == mf.Size && fi.ModTime().UnixNano() == mf.MTime {
			h.seed(f, mf)
			continue
		}
		text, err := os.ReadFile(f)
		if err != nil {
			return false
		}
		if headOf(f, text) != mf.Head {
			return false
		}
		mf.Size, mf.MTime, mf.Sum = fi.Size(), fi.ModTime().UnixNano(), h.file(f, nil)
		m.Files[f] = mf
		*changed = true
	}
	return true
}

func loadManifest(root, env string) *manifest {
	p := manifestPath(root, env)
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var m manifest
	if json.Unmarshal(b, &m) != nil || m.Format != manifestFormat || m.Root != root || m.Env != env {
		return nil
	}
	now := time.Now()
	_ = os.Chtimes(p, now, now) // the trim keeps manifests in use
	return &m
}

// manifestMaxAge is how long a manifest that no daemon read or wrote stays
// on disk. A var for tests.
var manifestMaxAge = 14 * 24 * time.Hour

// lastManifestTrim is the time of the last trimManifests, in Unix
// nanoseconds.
var lastManifestTrim atomic.Int64

// trimManifests removes, at most once an hour, the manifests in dir that no
// daemon read or wrote in manifestMaxAge, the temporary files of writers
// that died, and the directories of older manifest formats. Each workspace
// root and environment has its own manifest: without the trim, every
// checkout ever opened leaves one behind.
func trimManifests(dir string) {
	now := time.Now()
	last := lastManifestTrim.Load()
	if now.UnixNano()-last < int64(time.Hour) || !lastManifestTrim.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	base := filepath.Dir(dir)
	dirs, _ := os.ReadDir(base)
	for _, e := range dirs {
		// Only older formats: a newer daemon may run beside this one.
		n, err := strconv.Atoi(strings.TrimPrefix(e.Name(), "manifest-"))
		if e.IsDir() && strings.HasPrefix(e.Name(), "manifest-") && err == nil && n < manifestFormat {
			_ = os.RemoveAll(filepath.Join(base, e.Name()))
		}
	}
	files, _ := os.ReadDir(dir)
	for _, e := range files {
		fi, err := e.Info()
		if err != nil || e.IsDir() {
			continue
		}
		age := now.Sub(fi.ModTime())
		if strings.HasSuffix(e.Name(), ".tmp") && age > time.Hour || age > manifestMaxAge {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// saves tracks the manifest writes that run beside the requests: the
// daemon waits for them before it exits, and the tests before their cache
// directory goes away. A bare "go m.save()" has no owner (see
// TestNoUntrackedSaves).
var saves sync.WaitGroup

// saveLater writes m in the background.
func (m *manifest) saveLater() { saves.Go(func() { _ = m.save() }) }

// save writes m atomically; another daemon may read it at the same time.
func (m *manifest) save() error {
	p := manifestPath(m.Root, m.Env)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	m.mu.Lock()
	b, err := json.Marshal(m)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.%p.tmp", p, os.Getpid(), m)
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		return err
	}
	trimManifests(filepath.Dir(p))
	return nil
}

// headsMatch reports whether the unsaved documents keep their files'
// headers: the graph of m holds for them too.
func (m *manifest) headsMatch(dirty map[string][]byte) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for p, text := range dirty {
		mf, ok := m.Files[p]
		if !ok || headOf(p, text) != mf.Head {
			return false
		}
	}
	return true
}

// exportKey is the content key that an export listing of path depends on,
// or "" when g does not know path.
func exportKey(g *graph, ks *keys, path string) string {
	for _, id := range g.byPath[path] {
		if strings.Contains(id, " [") {
			continue
		}
		ks.mu.Lock()
		defer ks.mu.Unlock()
		return ks.of(id)
	}
	return ""
}

// seedExports returns the saved export listings that still hold.
func (m *manifest) seedExports(g *graph, ks *keys) map[string]listed {
	m.mu.Lock()
	ents := maps.Clone(m.Exports)
	m.mu.Unlock()
	out := map[string]listed{}
	for p, e := range ents {
		if e.L.Export == "" || e.Key == "" || exportKey(g, ks, p) != e.Key {
			continue
		}
		if _, err := os.Stat(e.L.Export); err != nil {
			continue // the build cache dropped it
		}
		out[p] = e.L
	}
	return out
}

// recordExports adds listings to m; it reports whether m changed.
func (m *manifest) recordExports(g *graph, ks *keys, ls map[string]listed) bool {
	changed := false
	for p, l := range ls {
		if l.Export == "" {
			continue
		}
		k := exportKey(g, ks, p)
		if k == "" {
			continue
		}
		m.mu.Lock()
		if e, ok := m.Exports[p]; !ok || e.Key != k || e.L.Export != l.Export {
			if m.Exports == nil {
				m.Exports = map[string]manExport{}
			}
			m.Exports[p] = manExport{Key: k, L: l}
			changed = true
		}
		m.mu.Unlock()
	}
	return changed
}
