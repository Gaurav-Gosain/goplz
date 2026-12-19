package goplz

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// The commands of the code lenses. The names and arguments are those of
// gopls 0.24, so editor settings written for gopls work unchanged.
const (
	cmdRunTests = "gopls.run_tests"
	cmdGenerate = "gopls.generate"
)

var lensCommands = []string{cmdRunTests, cmdGenerate}

// lensSource is the second argument of each lens command, as in gopls.
var lensSource = map[string]string{"source": "codelens"}

type lensCommand struct {
	Title     string `json:"title"`
	Command   string `json:"command"`
	Arguments []any  `json:"arguments"`
}

type codeLens struct {
	Range   lspRange    `json:"range"`
	Command lensCommand `json:"command"`
}

type runTestsArgs struct {
	URI        string   `json:"URI"`
	Tests      []string `json:"Tests"`
	Benchmarks []string `json:"Benchmarks"`
}

type generateArgs struct {
	Dir       string `json:"Dir"`
	Recursive bool   `json:"Recursive"`
}

// codeLenses answers textDocument/codeLens from the syntax of one file, as
// gopls 0.24 does: "run go generate ./..." and "run go generate" on the
// first //go:generate line, and, when the client turns on the "test" lens
// (initializationOptions codelenses.test, off by default as in gopls), "run
// test" and "run benchmark" on each test and benchmark of a _test.go file
// plus "run file benchmarks" on the package clause, sorted by position.
// Tests are found with the syntactic rule of go test, so a lens runs exactly
// what go test runs: unlike gopls, a method named TestX has no lens.
func (s *server) codeLenses(uri, path string) (any, error) {
	text, ok := s.source(path)
	if !ok || !strings.HasSuffix(path, ".go") {
		return nil, nil
	}
	fset := token.NewFileSet()
	af, _ := parser.ParseFile(fset, path, text, parser.ParseComments|parser.SkipObjectResolution|parser.AllErrors)
	if af == nil {
		return nil, nil
	}
	tf := fset.File(af.Pos())
	at := func(p token.Pos, n int) lspRange { return rangeIn(tf, text, p, p+token.Pos(n)) }
	out := []codeLens{}
	if s.testLens.Load() && strings.HasSuffix(path, "_test.go") {
		var benches []string
		for _, d := range af.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			r := at(fn.Pos(), 0)
			switch name := fn.Name.Name; {
			case isTestName(name, "Test") && isTestFunc(fn, "T"):
				out = append(out, codeLens{r, lensCommand{"run test", cmdRunTests, []any{runTestsArgs{URI: uri, Tests: []string{name}}, lensSource}}})
			case isTestName(name, "Benchmark") && isTestFunc(fn, "B"):
				benches = append(benches, name)
				out = append(out, codeLens{r, lensCommand{"run benchmark", cmdRunTests, []any{runTestsArgs{URI: uri, Benchmarks: []string{name}}, lensSource}}})
			}
		}
		if len(benches) > 0 {
			out = append(out, codeLens{at(af.Package, 0), lensCommand{"run file benchmarks", cmdRunTests, []any{runTestsArgs{URI: uri, Benchmarks: benches}, lensSource}}})
		}
	}
	const gg = "//go:generate"
generate:
	for _, g := range af.Comments {
		for _, c := range g.List {
			if !strings.HasPrefix(c.Text, gg) {
				continue
			}
			r, dir := at(c.Pos(), len(gg)), pathURI(filepath.Dir(path))
			out = append(out,
				codeLens{r, lensCommand{"run go generate ./...", cmdGenerate, []any{generateArgs{dir, true}, lensSource}}},
				codeLens{r, lensCommand{"run go generate", cmdGenerate, []any{generateArgs{dir, false}, lensSource}}})
			break generate
		}
	}
	slices.SortStableFunc(out, func(a, b codeLens) int {
		return cmp.Or(cmp.Compare(a.Range.Start.Line, b.Range.Start.Line), cmp.Compare(a.Range.Start.Character, b.Range.Start.Character))
	})
	return out, nil
}

// isTestName and isTestFunc are the rules of go test
// (cmd/go/internal/load/test.go): TestX but not Testable, and one parameter
// of type *T or *pkg.T for a test, B for a benchmark.
func isTestName(name, prefix string) bool {
	rest, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return false
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return rest == "" || !unicode.IsLower(r)
}

func isTestFunc(fn *ast.FuncDecl, arg string) bool {
	ps := fn.Type.Params.List
	if fn.Type.Results != nil && len(fn.Type.Results.List) > 0 || len(ps) != 1 || len(ps[0].Names) > 1 {
		return false
	}
	ptr, ok := ps[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch x := ptr.X.(type) {
	case *ast.Ident:
		return x.Name == arg
	case *ast.SelectorExpr:
		return x.Sel.Name == arg
	}
	return false
}

// executeCommand starts a code lens command. The go command runs in the
// background: the request returns at once, the output goes to the client
// as log messages, and a message reports the result, as in gopls.
func (s *server) executeCommand(command string, args []json.RawMessage) (any, error) {
	if dirty := s.dirtyDocs(); len(dirty) > 0 {
		var paths []string
		for p := range dirty {
			paths = append(paths, p)
		}
		slices.Sort(paths)
		return nil, fmt.Errorf("All files must be saved first (unsaved: %v).", paths)
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("%s: no arguments", command)
	}
	env := s.cfg.Env
	// One run at a time for each lens: a second click while the first run
	// is still going is an error. claim takes the run for key.
	var key string
	started := false
	claim := func(k string) error {
		if _, busy := s.runs.LoadOrStore(k, true); busy {
			return fmt.Errorf("%s is already running with these arguments. Wait for it to end.", command)
		}
		key = k
		return nil
	}
	defer func() {
		if key != "" && !started {
			s.runs.Delete(key)
		}
	}()
	switch command {
	case cmdRunTests:
		var a runTestsArgs
		if err := json.Unmarshal(args[0], &a); err != nil {
			return nil, fmt.Errorf("%s: %v", command, err)
		}
		if len(a.Tests)+len(a.Benchmarks) == 0 {
			return nil, fmt.Errorf("No functions were provided")
		}
		dir, err := s.commandDir(a.URI, true)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", command, err)
		}
		if err := claim(strings.Join([]string{command, dir, strings.Join(a.Tests, ","), strings.Join(a.Benchmarks, ",")}, "\x00")); err != nil {
			return nil, err
		}
		started = true
		go func() {
			defer s.runs.Delete(key)
			s.runTests(env, dir, a.Tests, a.Benchmarks)
		}()
	case cmdGenerate:
		var a generateArgs
		if err := json.Unmarshal(args[0], &a); err != nil {
			return nil, fmt.Errorf("%s: %v", command, err)
		}
		dir, err := s.commandDir(a.Dir, false)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", command, err)
		}
		if err := claim(strings.Join([]string{command, dir, strconv.FormatBool(a.Recursive)}, "\x00")); err != nil {
			return nil, err
		}
		pattern, title := ".", "Running go generate ."
		if a.Recursive {
			pattern, title = "./...", "Running go generate ./..."
		}
		started = true
		go func() {
			defer s.runs.Delete(key)
			end := s.progress(title, "")
			defer end()
			if err := s.goPiped(env, dir, "generate", "-x", pattern); err != nil {
				s.showMessage(1, "go generate "+pattern+": "+err.Error())
			}
		}()
	default:
		return nil, fmt.Errorf("unknown command %s", command)
	}
	return nil, nil
}

// commandDir returns the directory a lens command runs in: uri itself, or
// with file set the directory of the file uri. It must be an absolute path
// inside a workspace folder of the session; anything else ("file://",
// "file:///", another scheme) would run the go command elsewhere. The
// caller holds s.mu.
func (s *server) commandDir(uri string, file bool) (string, error) {
	p := uriPath(uri)
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%q is not a file URI", uri)
	}
	dir := realPath(p)
	if file {
		dir = filepath.Dir(dir)
	}
	for _, f := range s.folders { // s.mu is held (executeCommand)
		if rel, err := filepath.Rel(f, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return dir, nil
		}
	}
	return "", fmt.Errorf("%s is not inside a workspace folder", dir)
}

// runTests runs each test and benchmark alone, then reports how many failed
// with the words of gopls.
func (s *server) runTests(env []string, dir string, tests, benches []string) {
	end := s.progress("Running go test", "")
	defer end()
	var out strings.Builder
	var mu sync.Mutex
	failed := func(args ...string) bool {
		err := s.goPipedTo(env, dir, func(line string) { mu.Lock(); out.WriteString(line + "\n"); mu.Unlock() }, args...)
		return err != nil
	}
	ft, fb := 0, 0
	for _, t := range tests {
		if failed("test", ".", "-v", "-count=1", "-run=^"+regexp.QuoteMeta(t)+"$") {
			ft++
		}
	}
	for _, b := range benches {
		if failed("test", ".", "-v", "-run=^$", "-bench=^"+regexp.QuoteMeta(b)+"$") {
			fb++
		}
	}
	title := "tests"
	switch {
	case len(tests) > 0 && len(benches) > 0:
		title = "tests and benchmarks"
	case len(benches) > 0:
		title = "benchmarks"
	}
	msg := "all " + title + " passed"
	switch {
	case ft > 0 && fb > 0:
		msg = fmt.Sprintf("%d / %d tests failed and %d / %d benchmarks failed", ft, len(tests), fb, len(benches))
	case ft > 0:
		msg = fmt.Sprintf("%d / %d tests failed", ft, len(tests))
	case fb > 0:
		msg = fmt.Sprintf("%d / %d benchmarks failed", fb, len(benches))
	}
	if ft+fb > 0 {
		msg += "\n" + out.String()
	}
	s.showMessage(3, msg)
}

// goPiped runs the go command and sends each line of its output to the
// client as a log message.
func (s *server) goPiped(env []string, dir string, args ...string) error {
	return s.goPipedTo(env, dir, nil, args...)
}

// goPipedTo runs the go command in the session context: when the session
// ends, the go command and its children (a test binary) are killed.
func (s *server) goPipedTo(env []string, dir string, also func(string), args ...string) error {
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir, cmd.Env = dir, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	r, w := io.Pipe()
	cmd.Stdout, cmd.Stderr = w, w
	done := make(chan struct{})
	go func() {
		defer close(done)
		pipeLines(r, func(line string) {
			s.logMessage(line)
			if also != nil {
				also(line)
			}
		})
	}()
	err := cmd.Run()
	w.Close()
	<-done
	return err
}

// maxLogLine is the longest line of go command output that goes to the
// client; the rest of a longer line is dropped.
const maxLogLine = 1 << 20

// pipeLines sends each line of r to emit, without its newline, and reads r
// to its end, so the writer on the other side of a pipe never blocks. (A
// bufio.Scanner stops at a line over its buffer size and leaves the go
// command blocked on the pipe.)
func pipeLines(r io.Reader, emit func(string)) {
	br := bufio.NewReaderSize(r, 64<<10)
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if n := maxLogLine - len(line); n > 0 {
			line = append(line, chunk[:min(len(chunk), n)]...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if len(line) > 0 {
			emit(strings.TrimSuffix(string(line), "\n"))
		}
		line = line[:0]
		if err != nil {
			return
		}
	}
}

// showMessage sends window/showMessage: typ 1 error, 2 warning, 3 info.
func (s *server) showMessage(typ int, msg string) {
	_ = s.out.write(message{JSONRPC: "2.0", Method: "window/showMessage", Params: raw(map[string]any{"type": typ, "message": msg})})
}

func (s *server) logMessage(msg string) {
	_ = s.out.write(message{JSONRPC: "2.0", Method: "window/logMessage", Params: raw(map[string]any{"type": 4, "message": msg})})
}
