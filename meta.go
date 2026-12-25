package goplz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// pkgMeta is what the server knows of one package variant from go list.
type pkgMeta struct {
	ID        string // import path, with " [p.test]" for a test variant
	Path      string // import path without the variant
	Name      string
	Dir       string
	Files     []string          // absolute paths of the Go files type checked together
	ImportMap map[string]string // source import path -> package ID, when they differ
	GoVersion string            // the module's go version, "go1.N" (empty: the toolchain's)
	Root      string            // module or workspace root
	Error     string
}

type listPkg struct {
	ImportPath   string
	Name         string
	Dir          string
	GoFiles      []string
	CgoFiles     []string
	TestGoFiles  []string
	XTestGoFiles []string
	ImportMap    map[string]string
	ForTest      string
	Module       *struct{ Path, Dir, GoVersion string }
	Error        *struct{ Err string }
}

// goCmd runs the go command in dir and returns its stdout. When ListRetry is
// set, a go list runs once more with the flag it returns.
func goCmd(env []string, dir string, args ...string) ([]byte, error) {
	return goCmdCtx(context.Background(), env, dir, args...)
}

// goCmdCtx is goCmd for the work of ctx: for background work (pauseCtx) no go
// command starts while the daemon is paused, the retry included.
func goCmdCtx(ctx context.Context, env []string, dir string, args ...string) ([]byte, error) {
	out, err := goCmd1(ctx, env, dir, args...)
	if errors.Is(err, errPaused) {
		return nil, err
	}
	if len(args) > 0 && args[0] == "list" && ListRetry != nil {
		text := string(out)
		if err != nil {
			text += err.Error()
		}
		if f := ListRetry(dir, env, text); f != "" {
			return goCmd1(ctx, env, dir, append([]string{"list", f}, args[1:]...)...)
		}
	}
	return out, err
}

// ListRetry, when set, is called after each go list with its directory, its
// environment and its output plus error. A non-empty result is a flag (for
// example -modfile=PATH) with which the go list runs once more. A program
// that embeds goplz uses it to give go list packages that the module does not
// require; goplz itself leaves it nil. Set it before the server starts.
var ListRetry func(dir string, env []string, text string) string

// onList, when set (tests), is called with the directory and arguments of
// each go list command.
var onList atomic.Pointer[func(dir string, args []string)]

// goLists counts go list runs (tests).
var goLists atomic.Int64

// onGoCmd, when set (tests), is called before each go command starts, with
// its directory and arguments; bg is true for background work (pauseCtx),
// and refused is true for one that does not start in a heap pause.
var onGoCmd atomic.Pointer[func(dir string, args []string, bg, refused bool)]

// errStopped: the work of a go command ended (its session ended), so
// the command did not start or was stopped. Callers treat it as a
// refusal in a pause: they record nothing from it.
var errStopped = fmt.Errorf("the session ended: %w", errPaused)

// pauseKey marks the context of background work: its value is a pauseGate.
type pauseKey struct{}

// pauseGate is what goCmd1 reads from the context of background work.
type pauseGate struct {
	paused func() bool
	// refused records a refused go command, for each scope (refusalScope)
	// that the context is in.
	refused []*atomic.Bool
}

// pauseCtx returns ctx for background work that must not start a go
// command while paused reports true.
func pauseCtx(ctx context.Context, paused func() bool) context.Context {
	return context.WithValue(ctx, pauseKey{}, pauseGate{paused: paused})
}

// refusalScope returns ctx with a new scope of refusal records, and a
// function that reports whether goCmd1 refused a go command in it. Work
// that misses a listing in a pause can compute wrong results (an import
// with no export data), so its caller keeps none of them. Foreground work
// has no gate: nothing is refused.
func refusalScope(ctx context.Context) (context.Context, func() bool) {
	g, _ := ctx.Value(pauseKey{}).(pauseGate) // foreground work: no paused
	b := new(atomic.Bool)
	g.refused = append(slices.Clip(g.refused), b)
	return context.WithValue(ctx, pauseKey{}, g), b.Load
}

// refusedIn reports whether goCmd1 refused a go command in the innermost
// refusal scope of ctx.
func refusedIn(ctx context.Context) bool {
	g, ok := ctx.Value(pauseKey{}).(pauseGate)
	return ok && len(g.refused) > 0 && g.refused[len(g.refused)-1].Load()
}

// goCmd1 starts every go command of goplz: one for background work does not
// start while the daemon is paused.
func goCmd1(ctx context.Context, env []string, dir string, args ...string) ([]byte, error) {
	g, _ := ctx.Value(pauseKey{}).(pauseGate)
	bg := g.paused != nil
	refuse := func(err error) ([]byte, error) {
		for _, b := range g.refused {
			b.Store(true)
		}
		return nil, err
	}
	if ctx.Err() != nil || bg && g.paused() {
		if f := onGoCmd.Load(); f != nil {
			(*f)(dir, args, bg, true)
		}
		if ctx.Err() != nil {
			return refuse(errStopped)
		}
		return refuse(errPaused)
	}
	if f := onGoCmd.Load(); f != nil {
		(*f)(dir, args, bg, false)
	}
	if len(args) > 0 && args[0] == "list" {
		goLists.Add(1)
		if f := onList.Load(); f != nil {
			(*f)(dir, args)
		}
	}
	cmd := exec.CommandContext(ctx, "go", args...)
	setProcGroup(cmd)
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = dir
	cmd.Env = env
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			// Killed with its session: its output is partial.
			return refuse(errStopped)
		}
		return out.Bytes(), fmt.Errorf("go %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

// errNoModule: go list cannot list a package outside a module.
var errNoModule = errors.New("the file is outside a Go module: no go.mod is in its directory or above it")

// inModule reports whether dir is in a module, a go.mod in dir or above it.
// In GOPATH mode (GO111MODULE=off in env) every directory counts.
func inModule(env []string, dir string) bool {
	mode := ""
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "GO111MODULE="); ok {
			mode = v
		}
	}
	if mode == "off" {
		return true
	}
	for d := dir; ; {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return true
		}
		p := filepath.Dir(d)
		if p == d {
			return false
		}
		d = p
	}
}

// listDir lists the package in dir and, with tests, its test variants.
func listDir(env []string, dir string, tests bool, overlay string) ([]listPkg, error) {
	return listDirCtx(context.Background(), env, dir, tests, overlay)
}

func listDirCtx(ctx context.Context, env []string, dir string, tests bool, overlay string) ([]listPkg, error) {
	args := []string{"list", "-e", "-json=ImportPath,Name,Dir,GoFiles,CgoFiles,TestGoFiles,XTestGoFiles,ImportMap,ForTest,Module,Error"}
	if tests {
		args = append(args, "-test")
	}
	if overlay != "" {
		args = append(args, "-overlay", overlay)
	}
	args = append(args, ".")
	out, err := goCmdCtx(ctx, env, dir, args...)
	if err != nil && len(out) == 0 {
		return nil, err
	}
	var pkgs []listPkg
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var p listPkg
		if err := dec.Decode(&p); err != nil {
			return nil, err
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

// variantFor picks the package variant that type checks file.
func variantFor(pkgs []listPkg, file string) (*pkgMeta, bool) {
	base := filepath.Base(file)
	isTest := strings.HasSuffix(base, "_test.go")
	for _, p := range pkgs {
		if strings.HasSuffix(p.ImportPath, ".test") && p.Name == "main" {
			continue // the generated test main
		}
		var files []string
		switch {
		case !isTest && p.ForTest == "":
			files = append(append(files, p.GoFiles...), p.CgoFiles...)
		case isTest && p.ForTest != "" && strings.HasSuffix(p.Name, "_test") && (slices.Contains(p.XTestGoFiles, base) || slices.Contains(p.GoFiles, base)):
			// go list -test names the files of the external test package
			// in its GoFiles.
			files = append(files, p.GoFiles...)
			files = append(files, p.XTestGoFiles...)
		case isTest && p.ForTest != "" && slices.Contains(p.TestGoFiles, base) && !strings.HasSuffix(p.Name, "_test"):
			files = append(append(files, p.GoFiles...), p.CgoFiles...)
			files = append(files, p.TestGoFiles...)
		default:
			continue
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
		if p.Module != nil {
			m.Root = p.Module.Dir
			if p.Module.GoVersion != "" {
				m.GoVersion = "go" + p.Module.GoVersion
			}
		}
		if p.Error != nil {
			m.Error = p.Error.Err
		}
		return m, true
	}
	return nil, false
}

// pkgFor returns the package that type checks file. A file that go list
// does not know (new and unsaved, or a generated overlay) joins the
// package of its directory.
func pkgFor(env []string, file, overlay string) (*pkgMeta, error) {
	return pkgForCtx(context.Background(), env, file, overlay)
}

// pkgForCtx is pkgFor for the work of ctx (goCmdCtx).
func pkgForCtx(ctx context.Context, env []string, file, overlay string) (*pkgMeta, error) {
	dir := filepath.Dir(file)
	tests := strings.HasSuffix(file, "_test.go")
	pkgs, err := listDirCtx(ctx, env, dir, tests, overlay)
	if err != nil {
		return nil, err
	}
	if m, ok := variantFor(pkgs, file); ok {
		return m, nil
	}
	// Not listed: the plain package of the directory plus the file.
	for _, p := range pkgs {
		if p.ForTest == "" && !strings.HasSuffix(p.ImportPath, ".test") {
			m, _ := variantFor([]listPkg{p}, filepath.Join(p.Dir, firstOr(p.GoFiles, "x.go")))
			if m == nil {
				m = &pkgMeta{ID: p.ImportPath, Path: p.ImportPath, Name: p.Name, Dir: dir}
			}
			if !slices.Contains(m.Files, file) {
				m.Files = append(m.Files, file)
			}
			return m, nil
		}
	}
	return &pkgMeta{ID: "command-line-arguments", Path: "command-line-arguments", Dir: dir, Files: []string{file}}, nil
}

func firstOr(s []string, d string) string {
	if len(s) > 0 {
		return s[0]
	}
	return d
}

// writeOverlay writes a go command overlay file for the unsaved documents
// and returns its path, or "" when there are none.
func writeOverlay(dir string, docs map[string][]byte) (string, error) {
	if len(docs) == 0 {
		return "", nil
	}
	type ov struct{ Replace map[string]string }
	o := ov{Replace: map[string]string{}}
	keys := make([]string, 0, len(docs))
	for k := range docs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for i, path := range keys {
		f := filepath.Join(dir, fmt.Sprintf("f%d.go", i))
		if err := os.WriteFile(f, docs[path], 0o600); err != nil {
			return "", err
		}
		o.Replace[path] = f
	}
	b, _ := json.Marshal(o)
	p := filepath.Join(dir, "overlay.json")
	return p, os.WriteFile(p, b, 0o600)
}

// splitPrograms handles a directory of single-file programs: two or more
// files of a package main each declare func main, and each is built alone
// (go run file.go). The go command lists them as one package, which gives
// "main redeclared" on every file. For a file that declares func main it
// returns that file as its own package; for another file, the package
// without those files. It returns nil for any other package.
func splitPrograms(m *pkgMeta, path string, src func(string) ([]byte, bool)) *pkgMeta {
	if m.Name != "main" || strings.HasSuffix(path, "_test.go") {
		return nil
	}
	var mains []string
	for _, f := range m.Files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		if text, ok := src(f); ok && declaresMain(f, text) {
			mains = append(mains, f)
		}
	}
	if len(mains) < 2 {
		return nil
	}
	p := *m
	if slices.Contains(mains, path) {
		p.ID = m.ID + " (" + filepath.Base(path) + ")"
		p.Files = []string{path}
		return &p
	}
	p.Files = slices.DeleteFunc(slices.Clone(m.Files), func(f string) bool { return slices.Contains(mains, f) })
	return &p
}

// declaresMain reports whether a file declares a top-level func main.
func declaresMain(name string, text []byte) bool {
	f, err := parser.ParseFile(token.NewFileSet(), name, text, parser.SkipObjectResolution)
	if f == nil {
		return false
	}
	_ = err // a file with syntax errors still counts when its func main parses
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "main" {
			return true
		}
	}
	return false
}
