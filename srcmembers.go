package goplz

import (
	"bytes"
	"go/ast"
	"go/build"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// srcMember is an exported top-level declaration of a package that the
// realm has not listed, read from its source files: completion of X.Sel
// offers it without a go list or a type check.
type srcMember struct {
	name   string
	kind   int    // completion item kind
	detail string // the declared type, as the source writes it
}

// stamped is the files a cache entry was read from: a later lookup reads
// them again when a file of the directory is added, removed or changed.
type stamped struct {
	files   []string
	stamps  []fileStamp
	dirTime time.Time
}

// srcPkg is the members of one package directory.
type srcPkg struct {
	stamped
	members []srcMember
}

// dirImports is the import paths of the Go files of one directory.
type dirImports struct {
	stamped
	paths []string
}

func stampFiles(dir string, files []string) stamped {
	st := stamped{files: files}
	if fi, err := os.Stat(dir); err == nil {
		st.dirTime = fi.ModTime()
	}
	for _, f := range files {
		var fs fileStamp
		if fi, err := os.Stat(f); err == nil {
			fs = fileStamp{fi.ModTime(), fi.Size()}
		}
		st.stamps = append(st.stamps, fs)
	}
	return st
}

type fileStamp struct {
	mod  time.Time
	size int64
}

// memberChoices returns the import paths for X.Sel with X == name, best
// first, as gopls chooses: an import of a file of the same package, then
// the standard library, then the workspace and its dependencies. The first
// sibling paths are the imports of files of the same package.
func (s *server) memberChoices(c *checked, file, name string) (out []string, sibling int) {
	for _, imp := range s.siblingImports(file) {
		p, n, _ := strings.Cut(imp, " ")
		if n == name && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	sibling = len(out)
	for _, p := range s.importCandidates(file, name, false) {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, sibling
}

// siblingImports returns the imports of the Go files in the directory of
// file, as "path name" (name is the local name: the alias, or the package
// name the path suggests). The check of file may hold that file only, before
// go list runs, so the directory is read; the editor's text wins over the
// disk. Test files count only for a test file.
func (s *server) siblingImports(file string) []string {
	dir := filepath.Dir(file)
	files := s.buildFiles(dir)
	if strings.HasSuffix(file, "_test.go") {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if n := e.Name(); strings.HasSuffix(n, "_test.go") {
				files = append(files, filepath.Join(dir, n))
			}
		}
	}
	open := false
	for _, f := range files {
		if _, ok := s.docs[f]; ok {
			open = true
		}
	}
	if e := s.dirImps[dir]; e != nil && !open && e.fresh(dir, files) {
		return e.paths
	}
	e := &dirImports{stamped: stampFiles(dir, files)}
	fset := token.NewFileSet()
	for _, f := range files {
		var src any
		if d, ok := s.docs[f]; ok {
			src = d.text
		}
		af, _ := parser.ParseFile(fset, f, src, parser.ImportsOnly|parser.SkipObjectResolution)
		if af == nil {
			continue
		}
		for _, spec := range af.Imports {
			p, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}
			n := pathName(p)
			if spec.Name != nil {
				n = spec.Name.Name
			}
			e.paths = append(e.paths, p+" "+n)
		}
	}
	if !open {
		if s.dirImps == nil {
			s.dirImps = map[string]*dirImports{}
		}
		s.dirImps[dir] = e
	}
	return e.paths
}

// sourceMembers returns the exported members of the package at import path
// p, read from its source files: the standard library from GOROOT, a
// workspace package from the files of the graph, or, before the graph is
// in memory, a package of the file's module from its directory. ok is
// false when the package has no files that goplz can find.
func (s *server) sourceMembers(c *checked, file, p string) ([]srcMember, bool) {
	var files []string
	if isStdPath(p) {
		files = s.buildFiles(filepath.Join(s.goroot(), "src", filepath.FromSlash(p)))
	} else if g := s.peekGraph(file); g != nil {
		for _, w := range g.pkgs {
			if m := w.meta; m.Path == p && m.ID == m.Path {
				files = m.Files
				break
			}
		}
	}
	if len(files) == 0 {
		if dir, ok := moduleDir(c.meta, p); ok {
			files = s.buildFiles(dir)
		}
	}
	if len(files) == 0 {
		return nil, false
	}
	dir := filepath.Dir(files[0])
	open := false
	for _, f := range files {
		if _, ok := s.docs[f]; ok {
			open = true // the editor's text, not the disk: not cached
		}
	}
	if e := s.srcPkgs[dir]; e != nil && !open && e.fresh(dir, files) {
		return e.members, true
	}
	e := &srcPkg{stamped: stampFiles(dir, files)}
	fset := token.NewFileSet()
	for _, f := range files {
		var src any
		if d, ok := s.docs[f]; ok {
			src = d.text
		}
		af, err := parser.ParseFile(fset, f, src, parser.SkipObjectResolution)
		if af == nil {
			continue
		}
		_ = err // a file with syntax errors still gives its good declarations
		e.members = append(e.members, sourceDecls(fset, af)...)
	}
	if !open {
		if s.srcPkgs == nil {
			s.srcPkgs = map[string]*srcPkg{}
		}
		s.srcPkgs[dir] = e
	}
	return e.members, true
}

// fresh reports whether the members still match the files: the same files,
// none changed, and no file added to or removed from the directory.
func (e *stamped) fresh(dir string, files []string) bool {
	if len(files) != len(e.files) {
		return false
	}
	if fi, err := os.Stat(dir); err != nil || !fi.ModTime().Equal(e.dirTime) {
		return false
	}
	for i, f := range files {
		fi, err := os.Stat(f)
		if f != e.files[i] || err != nil || !fi.ModTime().Equal(e.stamps[i].mod) || fi.Size() != e.stamps[i].size {
			return false
		}
	}
	return true
}

// moduleDir returns the directory of import path p when p is in the module
// of the package meta: the module path is meta's path without its
// directory below the module root.
func moduleDir(meta *pkgMeta, p string) (string, bool) {
	if meta == nil || meta.Root == "" {
		return "", false
	}
	rel, err := filepath.Rel(meta.Root, meta.Dir)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", false
	}
	mod := meta.Path
	if rel != "." {
		var ok bool
		if mod, ok = strings.CutSuffix(meta.Path, "/"+filepath.ToSlash(rel)); !ok {
			return "", false
		}
	}
	rest, ok := strings.CutPrefix(p, mod+"/")
	if !ok || rest == "" {
		return "", false
	}
	return filepath.Join(meta.Root, filepath.FromSlash(rest)), true
}

// buildFiles returns the Go files of a directory that the build of the
// session's GOOS and GOARCH uses, without tests.
func (s *server) buildFiles(dir string) []string {
	ctx := build.Default
	ctx.GOROOT = s.goroot()
	if v := goEnvOf(s.cfg.Env, "GOOS"); v != "" {
		ctx.GOOS = v
	}
	if v := goEnvOf(s.cfg.Env, "GOARCH"); v != "" {
		ctx.GOARCH = v
	}
	ctx.CgoEnabled = goEnvOf(s.cfg.Env, "CGO_ENABLED") != "0"
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		if ok, err := ctx.MatchFile(dir, n); err == nil && ok {
			out = append(out, filepath.Join(dir, n))
		}
	}
	return out
}

// sourceDecls returns the exported top-level declarations of af: funcs
// without a receiver, types, vars and consts.
func sourceDecls(fset *token.FileSet, af *ast.File) []srcMember {
	expr := func(x ast.Expr) string {
		if x == nil {
			return ""
		}
		var b bytes.Buffer
		_ = printer.Fprint(&b, fset, x)
		return b.String()
	}
	var out []srcMember
	for _, d := range af.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name.IsExported() {
				out = append(out, srcMember{d.Name.Name, ckFunction, "func" + strings.TrimPrefix(expr(d.Type), "func")})
			}
		case *ast.GenDecl:
			for _, sp := range d.Specs {
				switch sp := sp.(type) {
				case *ast.TypeSpec:
					if !sp.Name.IsExported() {
						continue
					}
					k := ckClass
					switch sp.Type.(type) {
					case *ast.InterfaceType:
						k = ckInterface
					case *ast.StructType:
						k = ckStruct
					}
					out = append(out, srcMember{sp.Name.Name, k, sp.Name.Name})
				case *ast.ValueSpec:
					k := ckVariable
					if d.Tok == token.CONST {
						k = ckConstant
					}
					for _, n := range sp.Names {
						if n.IsExported() {
							out = append(out, srcMember{n.Name, k, expr(sp.Type)})
						}
					}
				}
			}
		}
	}
	return out
}
