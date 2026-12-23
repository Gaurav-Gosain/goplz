package goplz

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/tools/go/types/objectpath"
)

// Index is what a whole-package check leaves for queries across packages:
// every reference to a package-level object, field or method, and the
// method sets of the package's named types.
type Index struct {
	Package string   // package ID
	Files   []string // absolute paths; refs name files by index
	Refs    map[string][]ref
	Types   []typeRec
	Syms    []symRec
	Stored  bool `json:",omitempty"` // the worker wrote the segment; only Package is set
}

type ref struct {
	F, L, C, N int  // file index, 0-based line, byte column, byte length
	U, UN      int  // UTF-16 column and length
	D          bool // a declaration
}

type typeRec struct {
	Key        string // object key of the type name
	Iface      bool
	F, L, C, U int
	Methods    []methodRec // interface methods, or the method set of the pointer type
}

type methodRec struct {
	Name, Sig string
	Key       string // object key of the method, "" when promoted from another type
}

// objKey names an object across packages: its package path and its
// objectpath. Local objects, package names and builtins have none.
func objKey(enc *objectpath.Encoder, obj types.Object) string {
	if obj == nil || obj.Pkg() == nil {
		return ""
	}
	if _, ok := obj.(*types.PkgName); ok {
		return ""
	}
	if p := obj.Parent(); p != nil {
		if p != obj.Pkg().Scope() {
			return "" // local
		}
		// A package-level object: its objectpath is its name, but
		// objectpath gives none for unexported functions.
		return obj.Pkg().Path() + " " + obj.Name()
	}
	path, err := enc.For(obj)
	if err != nil {
		return ""
	}
	return obj.Pkg().Path() + " " + string(path)
}

func fullQual(p *types.Package) string { return p.Path() }

// sigOf writes a method's signature without parameter and result names:
// Write(b []byte) (int, error) implements Write(p []byte) (n int, err error).
func sigOf(m *types.Func) string {
	sig := m.Type().(*types.Signature)
	strip := func(t *types.Tuple) *types.Tuple {
		vs := make([]*types.Var, t.Len())
		for i := range t.Len() {
			vs[i] = types.NewParam(token.NoPos, nil, "", t.At(i).Type())
		}
		return types.NewTuple(vs...)
	}
	return types.TypeString(types.NewSignatureType(nil, nil, nil, strip(sig.Params()), strip(sig.Results()), sig.Variadic()), fullQual)
}

// buildIndex extracts the index of a package checked with every body.
func buildIndex(c *checked) *Index {
	idx := &Index{Package: c.meta.ID, Refs: map[string][]ref{}}
	fileIdx := map[string]int{}
	var enc objectpath.Encoder
	keys := map[types.Object]string{}
	key := func(obj types.Object) string {
		k, ok := keys[obj]
		if !ok {
			k = objKey(&enc, obj)
			keys[obj] = k
		}
		return k
	}
	add := func(id interface {
		Pos() token.Pos
	}, name string, obj types.Object, decl bool) {
		k := key(obj)
		if k == "" {
			return
		}
		p := c.fset.PositionFor(id.Pos(), false)
		fi, ok := fileIdx[p.Filename]
		if !ok {
			fi = len(idx.Files)
			fileIdx[p.Filename] = fi
			idx.Files = append(idx.Files, p.Filename)
		}
		idx.Refs[k] = append(idx.Refs[k], ref{F: fi, L: p.Line - 1, C: p.Column - 1, N: len(name), D: decl})
	}
	for id, obj := range c.info.Defs {
		if obj != nil {
			add(id, id.Name, obj, true)
		}
	}
	for id, obj := range c.info.Uses {
		add(id, id.Name, obj, false)
	}
	for _, rs := range idx.Refs {
		sort.Slice(rs, func(i, j int) bool {
			a, b := rs[i], rs[j]
			if a.F != b.F {
				return a.F < b.F
			}
			if a.L != b.L {
				return a.L < b.L
			}
			return a.C < b.C
		})
	}
	if c.pkg == nil {
		return idx
	}
	idx.Syms = symbolsOf(c, func(f string) int {
		fi, ok := fileIdx[f]
		if !ok {
			fi = len(idx.Files)
			fileIdx[f] = fi
			idx.Files = append(idx.Files, f)
		}
		return fi
	})
	scope := c.pkg.Scope()
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || tn.IsAlias() {
			continue
		}
		named, ok := tn.Type().(*types.Named)
		if !ok {
			continue
		}
		rec := typeRec{Key: key(tn)}
		if rec.Key == "" {
			continue
		}
		p := c.fset.PositionFor(tn.Pos(), false)
		if fi, ok := fileIdx[p.Filename]; ok {
			rec.F, rec.L, rec.C = fi, p.Line-1, p.Column-1
		} else {
			rec.F = -1
		}
		if it, ok := named.Underlying().(*types.Interface); ok {
			rec.Iface = true
			for i := range it.NumMethods() {
				m := it.Method(i)
				rec.Methods = append(rec.Methods, methodRec{Name: m.Name(), Sig: sigOf(m), Key: key(m)})
			}
		} else {
			ms := types.NewMethodSet(types.NewPointer(named))
			for i := range ms.Len() {
				m := ms.At(i).Obj().(*types.Func)
				k := ""
				if len(ms.At(i).Index()) == 1 {
					k = key(m)
				}
				rec.Methods = append(rec.Methods, methodRec{Name: m.Name(), Sig: sigOf(m), Key: k})
			}
		}
		idx.Types = append(idx.Types, rec)
	}
	return idx
}

// IndexRequest asks the worker for the indexes of packages.
type IndexRequest struct {
	Env      []string
	Overlays map[string]string
	Pkgs     []*pkgMeta
	// DeclOnly names packages outside the workspace: their indexes keep
	// types and symbols, from a check without function bodies.
	DeclOnly map[string]bool
	// Store is the segment directory and Keys the segment key of each
	// package: the worker writes the segments itself.
	Store string
	Keys  map[string]string
}

// fillUTF16 sets the UTF-16 columns of idx from the files' text.
func fillUTF16(idx *Index, src sourceFunc) {
	lines := make([][][]byte, len(idx.Files))
	line := func(f, l int) []byte {
		if f < 0 || f >= len(lines) {
			return nil
		}
		if lines[f] == nil {
			text, _ := src(idx.Files[f])
			lines[f] = bytes.Split(text, []byte("\n"))
		}
		if l >= 0 && l < len(lines[f]) {
			return lines[f][l]
		}
		return nil
	}
	conv := func(f, l, c int) int {
		ls := line(f, l)
		if isASCII(ls) {
			return c
		}
		return utf16Col(ls, c)
	}
	for _, rs := range idx.Refs {
		for i := range rs {
			r := &rs[i]
			r.U = conv(r.F, r.L, r.C)
			r.UN = conv(r.F, r.L, r.C+r.N) - r.U
		}
	}
	for i := range idx.Types {
		t := &idx.Types[i]
		t.U = conv(t.F, t.L, t.C)
	}
	for i := range idx.Syms {
		s := &idx.Syms[i]
		s.U = conv(s.F, s.L, s.C)
	}
}

func isASCII(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return false
		}
	}
	return true
}

// RunIndex checks each package of req with every body and writes one
// JSON Index per line to out.
func RunIndex(req IndexRequest, out io.Writer) error {
	tmp, err := os.MkdirTemp("", "goplz-index-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	dirty := map[string][]byte{}
	for p, t := range req.Overlays {
		if b, err := os.ReadFile(p); err != nil || !bytes.Equal(b, []byte(t)) {
			dirty[p] = []byte(t)
		}
	}
	ov, err := writeOverlay(tmp, dirty)
	if err != nil {
		return err
	}
	env := req.Env
	if env == nil {
		env = os.Environ()
	}
	src := func(path string) ([]byte, bool) {
		if t, ok := req.Overlays[path]; ok {
			return []byte(t), true
		}
		b, err := os.ReadFile(path)
		return b, err == nil
	}
	r := newRealm(env, ov)
	enc := json.NewEncoder(out)
	for _, meta := range req.Pkgs {
		decl := req.DeclOnly[meta.ID]
		r.mu.Lock()
		c := check(r, meta, src, nil, !decl)
		r.mu.Unlock()
		idx := buildIndex(c)
		if decl {
			// Keep only declarations: implementations need their positions.
			for k, rs := range idx.Refs {
				var ds []ref
				for _, r := range rs {
					if r.D {
						ds = append(ds, r)
					}
				}
				if len(ds) == 0 {
					delete(idx.Refs, k)
				} else {
					idx.Refs[k] = ds
				}
			}
		}
		fillUTF16(idx, src)
		if k := req.Keys[meta.ID]; req.Store != "" && k != "" {
			if newSegStore(req.Store).put(k, encodeSegment(idx, meta.Dir)) == nil {
				idx = &Index{Package: idx.Package, Stored: true}
			}
		}
		if err := enc.Encode(idx); err != nil {
			return err
		}
	}
	return nil
}

// ServeIndex runs RunIndex on a JSON IndexRequest from in.
func ServeIndex(in io.Reader, out io.Writer) error {
	var req IndexRequest
	if err := json.NewDecoder(in).Decode(&req); err != nil {
		return err
	}
	w := bufio.NewWriter(out)
	defer w.Flush()
	return RunIndex(req, w)
}

// ----- the workspace graph -----

type wsPkg struct {
	meta    *pkgMeta
	imports []string // package IDs
	main    bool     // in a workspace module
	ext     string   // identity of a package outside the workspace
}

type graph struct {
	root   string
	pkgs   map[string]*wsPkg
	rdeps  map[string][]string
	byPath map[string][]string // import path -> IDs of its variants
	byFile map[string][]string // file -> IDs of the variants that check it
}

// workspaceRootCtx returns the go.work or go.mod directory of dir. Its
// only error is errPaused: the go env is refused for the work of ctx.
func workspaceRootCtx(ctx context.Context, env []string, dir string) (string, error) {
	out, err := goCmdCtx(ctx, env, dir, "env", "GOWORK", "GOMOD")
	if errors.Is(err, errPaused) {
		return "", err
	}
	if err != nil {
		return dir, nil
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l != "" && l != "off" && l != os.DevNull {
			return filepath.Dir(l), nil
		}
	}
	return dir, nil
}

func loadGraph(env []string, root, overlay string) (*graph, error) {
	return loadGraphCtx(context.Background(), env, root, overlay)
}

// loadGraphCtx is loadGraph for the work of ctx: no go command of it
// starts in a pause of background work (goCmdCtx).
func loadGraphCtx(ctx context.Context, env []string, root, overlay string) (*graph, error) {
	args := []string{"list", "-e", "-test", "-deps", "-json=ImportPath,Name,Dir,GoFiles,CgoFiles,TestGoFiles,XTestGoFiles,Imports,ImportMap,ForTest,Module,Standard"}
	if overlay != "" {
		args = append(args, "-overlay", overlay)
	}
	patterns := []string{"./..."}
	if _, err := os.Stat(filepath.Join(root, "go.work")); err == nil {
		// ./... stops at nested modules: list every workspace module.
		mods, err := goCmdCtx(ctx, env, root, "list", "-m", "-f", "{{.Path}}")
		if errors.Is(err, errPaused) {
			return nil, err // not ./... at the workspace root after a quick resume
		}
		if err == nil {
			patterns = nil
			for _, m := range strings.Fields(string(mods)) {
				patterns = append(patterns, m+"/...")
			}
		}
	}
	out, err := goCmdCtx(ctx, env, root, append(args, patterns...)...)
	if err != nil && len(out) == 0 {
		return nil, err
	}
	gv, err := goCmdCtx(ctx, env, root, "env", "GOVERSION")
	if errors.Is(err, errPaused) {
		return nil, err
	}
	gover := strings.TrimSpace(string(gv))
	g := &graph{root: root, pkgs: map[string]*wsPkg{}, rdeps: map[string][]string{}, byPath: map[string][]string{}}
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var p struct {
			listPkg
			Imports  []string
			Standard bool
			Module   *struct {
				Path, Version, Dir, GoVersion string
				Main                          bool
			}
		}
		if dec.Decode(&p) != nil {
			break
		}
		if p.Name == "main" && strings.HasSuffix(p.ImportPath, ".test") {
			continue
		}
		var files []string
		switch {
		case p.ForTest == "":
			files = append(append(files, p.GoFiles...), p.CgoFiles...)
		case strings.HasSuffix(p.Name, "_test"):
			files = append(append(files, p.GoFiles...), p.XTestGoFiles...)
		default:
			files = append(append(append(files, p.GoFiles...), p.CgoFiles...), p.TestGoFiles...)
		}
		m := &pkgMeta{ID: p.ImportPath, Path: p.ImportPath, Name: p.Name, Dir: p.Dir, ImportMap: p.ImportMap}
		if i := strings.Index(m.Path, " ["); i >= 0 {
			m.Path = m.Path[:i]
		}
		seen := map[string]bool{}
		for _, f := range files {
			if !seen[f] {
				seen[f] = true
				m.Files = append(m.Files, filepath.Join(p.Dir, f))
			}
		}
		w := &wsPkg{meta: m, imports: p.Imports}
		if p.Module != nil {
			m.Root = p.Module.Dir
			if p.Module.GoVersion != "" {
				m.GoVersion = "go" + p.Module.GoVersion
			}
			w.main = p.Module.Main
			w.ext = p.Module.Path + "@" + p.Module.Version
		}
		if p.Standard {
			w.ext = "std@" + gover
		}
		g.pkgs[m.ID] = w
		g.byPath[m.Path] = append(g.byPath[m.Path], m.ID)
	}
	g.link()
	return g, nil
}

// link computes the reverse dependencies and the file index of g.
func (g *graph) link() {
	g.byFile = map[string][]string{}
	for id, w := range g.pkgs {
		for _, f := range w.meta.Files {
			g.byFile[f] = append(g.byFile[f], id)
		}
		if !w.main {
			continue
		}
		for _, imp := range w.imports {
			g.rdeps[imp] = append(g.rdeps[imp], id)
		}
	}
	for _, ids := range g.byFile {
		sort.Strings(ids)
	}
}

func must(b []byte, _ error) []byte { return b }

// closure returns the packages that may refer to an object of the package
// with import path path: its variants (in or outside the workspace) and
// their workspace importers, transitively. gopls searches the same set.
func (g *graph) closure(path string) []string {
	seen := map[string]bool{}
	var out []string
	var walk func(id string)
	walk = func(id string) {
		if seen[id] {
			return
		}
		seen[id] = true
		if w := g.pkgs[id]; w != nil && w.main {
			out = append(out, id)
		}
		for _, r := range g.rdeps[id] {
			walk(r)
		}
	}
	for _, id := range g.byPath[path] {
		if w := g.pkgs[id]; w != nil && !w.main && !seen[id] {
			out = append(out, id) // the declaring package, outside the workspace
		}
		walk(id)
	}
	sort.Strings(out)
	return out
}

func (g *graph) mainIDs() []string {
	var out []string
	for id, w := range g.pkgs {
		if w.main {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// ----- content keys -----

type hasher struct {
	mu    sync.Mutex
	files map[string]fileHash // by path
}

type fileHash struct {
	size  int64
	mtime time.Time
	sum   string
}

// seed records the content hash of a file from a manifest.
func (h *hasher) seed(path string, mf manFile) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.files[path]; !ok {
		h.files[path] = fileHash{size: mf.Size, mtime: time.Unix(0, mf.MTime), sum: mf.Sum}
	}
}

func (h *hasher) file(path string, overlay map[string][]byte) string {
	if b, ok := overlay[path]; ok {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	fi, err := os.Stat(path)
	if err != nil {
		return "missing"
	}
	h.mu.Lock()
	fh, ok := h.files[path]
	h.mu.Unlock()
	if ok && fh.size == fi.Size() && fh.mtime.Equal(fi.ModTime()) {
		return fh.sum
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "missing"
	}
	s := sha256.Sum256(b)
	fh = fileHash{size: fi.Size(), mtime: fi.ModTime(), sum: hex.EncodeToString(s[:])}
	h.mu.Lock()
	h.files[path] = fh
	h.mu.Unlock()
	return fh.sum
}

// indexVersion changes whenever the Index format or its meaning does.
const indexVersion = "goplz-index-5"

// keys computes content keys of workspace packages: the index format, the
// go version and build environment, the package's files, and the keys of
// its imports (identities for packages outside the workspace).
type keys struct {
	mu      sync.Mutex
	gen     uint64
	g       *graph
	h       *hasher
	env     string
	overlay map[string][]byte
	memo    map[string]string
}

func (k *keys) of(id string) string {
	if s, ok := k.memo[id]; ok {
		return s
	}
	k.memo[id] = "cycle"
	w := k.g.pkgs[id]
	hw := sha256.New()
	fmt.Fprintf(hw, "%s\x00%s\x00%s\x00", indexVersion, k.env, id)
	if w == nil {
		fmt.Fprintf(hw, "unknown\x00")
	} else if !w.main {
		fmt.Fprintf(hw, "ext %s\x00", w.ext)
	} else {
		fmt.Fprintf(hw, "go %s\x00", w.meta.GoVersion)
		for _, f := range w.meta.Files {
			// Names relative to the package directory: worktrees with the
			// same files share keys and segments.
			name := f
			if r, err := filepath.Rel(w.meta.Dir, f); err == nil && !strings.HasPrefix(r, "..") {
				name = r
			}
			fmt.Fprintf(hw, "f %s %s\x00", name, k.h.file(f, k.overlay))
		}
		imps := slices.Clone(w.imports)
		sort.Strings(imps)
		for _, imp := range imps {
			fmt.Fprintf(hw, "i %s %s\x00", imp, k.of(imp))
		}
	}
	s := hex.EncodeToString(hw.Sum(nil))
	k.memo[id] = s
	return s
}
