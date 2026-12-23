package goplz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/build"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/ast/astutil"
)

// edits returns the text edits that turn old into new: one edit for the
// lines between their common prefix and suffix.
func edits(old, new []byte) []textEdit {
	if bytes.Equal(old, new) {
		return []textEdit{}
	}
	ol := bytes.SplitAfter(old, []byte("\n"))
	nl := bytes.SplitAfter(new, []byte("\n"))
	p := 0
	for p < len(ol) && p < len(nl) && bytes.Equal(ol[p], nl[p]) {
		p++
	}
	s := 0
	for s < len(ol)-p && s < len(nl)-p && bytes.Equal(ol[len(ol)-1-s], nl[len(nl)-1-s]) {
		s++
	}
	var b bytes.Buffer
	for _, l := range nl[p : len(nl)-s] {
		b.Write(l)
	}
	endLine := len(ol) - s
	return []textEdit{{Range: lspRange{Start: lspPos{p, 0}, End: lspPos{endLine, 0}}, NewText: b.String()}}
}

// formatting returns the edits of gofmt for the document.
func (s *server) formatting(path string) (any, error) {
	text, ok := s.source(path)
	if !ok {
		return nil, nil
	}
	out, err := format.Source(text)
	if err != nil {
		return nil, nil // a file that does not parse is left as it is, as gopls does
	}
	return edits(text, out), nil
}

// stdPackages lists the import paths of the standard library that a file
// outside it may import (no internal or vendor packages), once per
// environment. The list comes from GOROOT/src: no go list runs.
func (s *server) stdPackages() []string {
	ctx, err := s.buildContextCtx(s.goCtx(false))
	if err != nil {
		return nil // the session ends: nothing is cached from a refused go env
	}
	sh := s.cfg.Shared
	k := envKey(s.cfg.Env)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.std == nil {
		sh.std = map[string][]string{}
	}
	if l, ok := sh.std[k]; ok {
		return l
	}
	var l []string
	for _, p := range stdList(ctx) {
		if !strings.Contains(p, "internal") && !strings.HasPrefix(p, "vendor/") {
			l = append(l, p)
		}
	}
	sh.std[k] = l
	return l
}

// buildContext returns the build context of the session's environment, once
// per environment (buildContextOf).
func (s *server) buildContext() build.Context {
	// With the session's context: its go env stops with the session, and
	// the lock it holds goes. A refused one is not cached.
	c, _ := s.buildContextCtx(s.goCtx(false))
	return c
}

// buildContextCtx is buildContext for the work of ctx. A refused go env
// (errPaused) is not cached.
func (s *server) buildContextCtx(gctx context.Context) (build.Context, error) {
	sh := s.cfg.Shared
	k := envKey(s.cfg.Env)
	// One go env at a time: a request during the one that initialize
	// started waits for it instead of running its own.
	sh.ctxMu.Lock()
	defer sh.ctxMu.Unlock()
	sh.mu.Lock()
	c, ok := sh.ctxs[k]
	sh.mu.Unlock()
	if ok {
		return c, nil
	}
	c, err := buildContextCtxOf(gctx, s.cfg.Env)
	if err != nil {
		return c, err
	}
	sh.mu.Lock()
	if sh.ctxs == nil {
		sh.ctxs = map[string]build.Context{}
	}
	sh.ctxs[k] = c
	sh.mu.Unlock()
	return c, nil
}

// buildContextOf returns the build context of the go command in env, from
// one go env: its GOROOT, GOOS, GOARCH and cgo setting, and the release tags
// of its Go version (not of the Go that built goplz).
func buildContextOf(env []string) build.Context {
	c, _ := buildContextCtxOf(context.Background(), env)
	return c
}

// buildContextCtxOf is buildContextOf for the work of gctx. Its only error
// is errPaused.
func buildContextCtxOf(gctx context.Context, env []string) (build.Context, error) {
	ctx := build.Default
	out, err := goCmdCtx(gctx, env, "", "env", "-json", "GOROOT", "GOOS", "GOARCH", "CGO_ENABLED", "GOVERSION")
	if errors.Is(err, errPaused) {
		return ctx, err
	}
	var v struct{ GOROOT, GOOS, GOARCH, CGO_ENABLED, GOVERSION string }
	if err != nil || json.Unmarshal(out, &v) != nil {
		return ctx, nil
	}
	ctx.GOROOT, ctx.GOOS, ctx.GOARCH = v.GOROOT, v.GOOS, v.GOARCH
	ctx.CgoEnabled = v.CGO_ENABLED == "1"
	// GOVERSION is "go1.N" or "go1.N.P" (with a suffix for devel builds).
	if rest, ok := strings.CutPrefix(v.GOVERSION, "go1."); ok {
		n := 0
		for _, r := range rest {
			if r < '0' || r > '9' {
				break
			}
			n = n*10 + int(r-'0')
		}
		if n > 0 {
			ctx.ReleaseTags = nil
			for i := 1; i <= n; i++ {
				ctx.ReleaseTags = append(ctx.ReleaseTags, "go1."+strconv.Itoa(i))
			}
		}
	}
	return ctx, nil
}

// stdList returns the packages of go list std for ctx: the directories
// below GOROOT/src, without cmd, testdata, builtin and names that start with
// "." or "_", that hold a Go file that ctx builds (a test file counts, as in
// go list std). Internal and vendor packages are in the list, as go list
// std prints them.
func stdList(ctx build.Context) []string {
	src := filepath.Join(ctx.GOROOT, "src")
	var out []string
	_ = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() || p == src {
			return nil
		}
		rel := filepath.ToSlash(p[len(src)+1:])
		if n := d.Name(); rel == "cmd" || n == "testdata" || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") {
			return filepath.SkipDir
		}
		if rel == "builtin" {
			return nil // documentation only; go list std leaves it out
		}
		ents, err := os.ReadDir(p)
		if err != nil {
			return nil
		}
		for _, e := range ents {
			n := e.Name()
			if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasPrefix(n, "_") || strings.HasPrefix(n, ".") {
				continue
			}
			if ok, err := ctx.MatchFile(p, n); err == nil && ok {
				out = append(out, rel)
				break
			}
		}
		return nil
	})
	return out
}

// importCandidates returns the import paths whose package is named name,
// best first: standard library, then the workspace and its dependencies
// (wait loads the workspace graph; else only a graph in memory and
// current counts, and no go list runs).
func (s *server) importCandidates(path, name string, wait bool) []string {
	var std, other []string
	for _, p := range s.stdPackages() {
		if pathName(p) == name {
			std = append(std, p)
		}
	}
	g := s.peekGraph(path)
	if g == nil && wait {
		g, _ = s.graphFor(path)
	}
	if g != nil {
		seen := map[string]bool{}
		for _, w := range g.pkgs {
			m := w.meta
			if m.Name == name && !seen[m.Path] && !strings.HasSuffix(m.Name, "_test") && !isStdPath(m.Path) && !slices.Contains(std, m.Path) && importable(m.Path, path, g) {
				seen[m.Path] = true
				other = append(other, m.Path)
			}
		}
	}
	byLen := func(l []string) {
		sort.Slice(l, func(i, j int) bool {
			if len(l[i]) != len(l[j]) {
				return len(l[i]) < len(l[j])
			}
			return l[i] < l[j]
		})
	}
	byLen(std)
	byLen(other)
	return append(std, other...)
}

func pathName(p string) string {
	b := path.Base(p)
	if strings.HasPrefix(b, "v") && len(b) > 1 && strings.Trim(b[1:], "0123456789") == "" {
		// A major version suffix: the name is the element before it.
		if d := path.Dir(p); d != "." {
			b = path.Base(d)
		}
	}
	b = strings.TrimPrefix(b, "go-")
	return strings.ReplaceAll(b, "-", "_")
}

func isStdPath(p string) bool {
	first, _, _ := strings.Cut(p, "/")
	return !strings.Contains(first, ".")
}

// importable reports whether the file at path may import p: internal
// packages only from below their parent.
func importable(p, file string, g *graph) bool {
	i := strings.LastIndex(p, "/internal")
	if i < 0 && !strings.HasPrefix(p, "internal/") {
		return !strings.HasSuffix(p, "/main") && p != "main"
	}
	parent := p[:max(i, 0)]
	// Find the import path of the file's package.
	for _, w := range g.pkgs {
		if slices.Contains(w.meta.Files, file) {
			return w.meta.Path == parent || strings.HasPrefix(w.meta.Path, parent+"/")
		}
	}
	return false
}

// organizeImports removes unused imports, adds missing ones and sorts the
// import block. wait lets it load the workspace graph for the packages to
// add.
func (s *server) organizeImports(path string, wait bool) ([]textEdit, error) {
	c, err := s.checkedFor(path)
	if err != nil {
		return nil, err
	}
	text := c.text[path]
	if text == nil {
		return nil, nil
	}
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, path, text, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, nil
	}
	checkedFile := c.files[path]
	if checkedFile == nil {
		return nil, nil
	}
	// Unused imports: a package name that no identifier of the file uses.
	used := map[*types.PkgName]bool{}
	for _, obj := range c.info.Uses {
		if pn, ok := obj.(*types.PkgName); ok {
			used[pn] = true
		}
	}
	var remove [][2]string // name, path
	for _, spec := range checkedFile.Imports {
		var pn *types.PkgName
		if spec.Name != nil {
			pn, _ = c.info.Defs[spec.Name].(*types.PkgName)
		} else {
			pn, _ = c.info.Implicits[spec].(*types.PkgName)
		}
		if spec.Name != nil && (spec.Name.Name == "_" || spec.Name.Name == ".") {
			continue
		}
		if pn != nil && !used[pn] {
			p, _ := strconv.Unquote(spec.Path.Value)
			name := ""
			if spec.Name != nil {
				name = spec.Name.Name
			}
			remove = append(remove, [2]string{name, p})
		}
	}
	// Missing imports: X.Sel where X resolves to nothing.
	missing := map[string]map[string]bool{} // name -> selectors
	ast.Inspect(checkedFile, func(n ast.Node) bool {
		se, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		x, ok := se.X.(*ast.Ident)
		if !ok || c.info.Uses[x] != nil || c.info.Defs[x] != nil {
			return true
		}
		if c.pkg != nil && c.pkg.Scope().Lookup(x.Name) != nil {
			return true
		}
		if missing[x.Name] == nil {
			missing[x.Name] = map[string]bool{}
		}
		missing[x.Name][se.Sel.Name] = true
		return true
	})
	var add []string
	names := slices.Sorted(func(yield func(string) bool) {
		for n := range missing {
			if !yield(n) {
				return
			}
		}
	})
	for _, name := range names {
		for _, p := range s.importCandidates(path, name, wait) {
			if s.exportsAll(p, path, missing[name]) {
				add = append(add, p)
				break
			}
		}
	}
	for _, r := range remove {
		if r[0] != "" {
			astutil.DeleteNamedImport(fset, af, r[0], r[1])
		} else {
			astutil.DeleteImport(fset, af, r[1])
		}
	}
	for _, p := range add {
		astutil.AddImport(fset, af, p)
	}
	sortImports(fset, af)
	var b bytes.Buffer
	if err := format.Node(&b, fset, af); err != nil {
		return nil, nil
	}
	return edits(text, groupImports(b.Bytes())), nil
}

// exportsAll reports whether the package p exports every name in sels.
func (s *server) exportsAll(p, file string, sels map[string]bool) bool {
	meta, err := s.metaFor(file) // before the realm lock: metaFor takes it too
	if err != nil {
		return false
	}
	r := s.getRealm()
	r.mu.Lock()
	defer r.mu.Unlock()
	// With the session's context: a go list under the realm lock stops
	// with the session, and the lock goes.
	ctx, refused := refusalScope(s.goCtx(false))
	pkg, err := r.loadCtx(ctx, meta.Dir, p, map[string]bool{})
	if err != nil || pkg == nil || refused() {
		return false
	}
	for sel := range sels {
		if o := pkg.Scope().Lookup(sel); o == nil || !o.Exported() {
			return false
		}
	}
	return true
}

// groupImports rewrites the first parenthesized import block of src as
// goimports does: standard library imports, a blank line, then the others,
// each group sorted. A block with comments is left as it is.
func groupImports(src []byte) []byte {
	s := string(src)
	i := strings.Index(s, "\nimport (\n")
	if i < 0 {
		return src
	}
	start := i + len("\nimport (\n")
	end := strings.Index(s[start:], "\n)")
	if end < 0 {
		return src
	}
	body := s[start : start+end]
	// Groups that the file already has stay, as goimports keeps them: only
	// a block of one group is split into standard library and the rest.
	if strings.Contains(body, "//") || strings.Contains(body, "/*") || strings.Contains(body, "\n\n") {
		return src
	}
	var std, other []string
	for _, l := range strings.Split(body, "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		q := l[strings.Index(l, "\"")+1:]
		p := strings.TrimSuffix(q, "\"")
		if isStdPath(p) {
			std = append(std, "\t"+l)
		} else {
			other = append(other, "\t"+l)
		}
	}
	key := func(l string) string { return l[strings.Index(l, "\""):] }
	sort.SliceStable(std, func(a, b int) bool { return key(std[a]) < key(std[b]) })
	sort.SliceStable(other, func(a, b int) bool { return key(other[a]) < key(other[b]) })
	nb := strings.Join(std, "\n")
	if len(std) > 0 && len(other) > 0 {
		nb += "\n\n"
	}
	nb += strings.Join(other, "\n")
	return []byte(s[:start] + nb + s[start+end:])
}

// sortImports sorts each group of the import declarations. astutil.AddImport
// already puts a new import into the group whose paths match it best.
func sortImports(fset *token.FileSet, af *ast.File) { ast.SortImports(fset, af) }
