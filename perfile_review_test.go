package goplz

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/tools/go/ast/astutil"
)

// TestPosInMatchesRangeOf checks posIn, which reads one line, against
// rangeOf, which scans from the file start, at every offset of files with
// multibyte runes and lines of each length.
func TestPosInMatchesRangeOf(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	pieces := []string{"a", "é", "中", "😀", "\n", "\n", "\t", " "}
	for range 200 {
		var b strings.Builder
		for range rnd.Intn(80) {
			b.WriteString(pieces[rnd.Intn(len(pieces))])
		}
		text := []byte(b.String())
		fset := token.NewFileSet()
		tf := fset.AddFile("x.go", -1, len(text))
		tf.SetLinesForContent(text)
		for off := 0; off <= len(text); off++ {
			p := tf.PositionFor(tf.Pos(off), false)
			want := rangeOf(text, p.Line-1, p.Column-1, p.Line-1, p.Column-1).Start
			if got := posIn(tf, text, tf.Pos(off)); got != want {
				t.Fatalf("%q at %d: posIn %v, rangeOf %v", text, off, got, want)
			}
		}
	}
}

// TestLinearPositions runs the per-file requests on a file of 30,000 lines
// and checks the work of each position conversion they use: posIn reads
// the line of the position only, and enclosingPath walks at most three
// declarations. (Counting the work of whole requests would count other
// sessions too; TestPerFileConversions keeps the requests on these
// conversions.) A conversion that scans from the file start made folding
// ranges on this file take 7 s.
func TestLinearPositions(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var b strings.Builder
	b.WriteString("package big\n\n//go:generate echo hi\n\nfunc g(n int) int { return n }\n\n")
	for i := range 10000 {
		fmt.Fprintf(&b, "// f%d: see https://example.com/%d\nfunc f%d(a int) { _ = []int{g(a + 1)} }\n\n", i, i, i)
	}
	src := b.String()
	if _, err := parser.ParseFile(token.NewFileSet(), "", src, 0); err != nil {
		t.Fatal(err)
	}
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/big\n\ngo 1.22\n", "big.go": src})
	f := filepath.Join(dir, "big.go")
	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(f), "languageId": "go", "version": 1, "text": src}})
	doc := map[string]any{"uri": pathURI(f)}
	var ps []lspPos
	for i := 0; i < 10000; i += 4 {
		ps = append(ps, lspPos{7 + 3*i, 30}, lspPos{6 + 3*i, 0}) // inside the call g(a + 1), and on a comment
	}
	lines := strings.Count(src, "\n")
	for _, r := range []struct {
		method string
		params map[string]any
	}{
		{"textDocument/inlayHint", map[string]any{"textDocument": doc, "range": lspRange{lspPos{0, 0}, lspPos{lines, 0}}}},
		{"textDocument/foldingRange", map[string]any{"textDocument": doc}},
		{"textDocument/documentLink", map[string]any{"textDocument": doc}},
		{"textDocument/codeLens", map[string]any{"textDocument": doc}},
		{"textDocument/selectionRange", map[string]any{"textDocument": doc, "positions": ps}},
	} {
		start := time.Now()
		raw := c.call(r.method, r.params)
		d := time.Since(start)
		t.Logf("%s: %v", r.method, d)
		var out []json.RawMessage
		if err := json.Unmarshal(raw, &out); err != nil || len(out) == 0 {
			t.Errorf("%s: no answer (%v): %.100s", r.method, err, raw)
		}
	}

	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "big.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	tf := fset.File(af.Pos())
	longest := 0
	for _, l := range strings.Split(src, "\n") {
		longest = max(longest, len(l))
	}
	for off := 0; off <= len(src); off += 7 {
		if _, n := posInScan(tf, []byte(src), tf.Pos(off)); n > longest {
			t.Fatalf("posIn at %d read %d bytes, more than the longest line (%d)", off, n, longest)
		}
		if _, n := enclosingPath(af, tf.Pos(off)); n > 3 {
			t.Fatalf("enclosingPath at %d walked %d declarations, want at most 3", off, n)
		}
	}
}

// TestPerFileConversions keeps the per-file requests on the linear
// position conversions: their files call no lineAt, rangeOf or offsetOf
// (each scans from the file start), and no PathEnclosingInterval outside
// enclosingPath (it sorts every top-level child on each call).
func TestPerFileConversions(t *testing.T) {
	scans := map[string]bool{"lineAt": true, "rangeOf": true, "offsetOf": true}
	for _, name := range []string{"folding.go", "links.go", "lens.go", "selection.go", "inlay.go"} {
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			fd, _ := d.(*ast.FuncDecl)
			ast.Inspect(d, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch f := call.Fun.(type) {
				case *ast.Ident:
					if scans[f.Name] {
						t.Errorf("%s: call of %s", fset.Position(call.Pos()), f.Name)
					}
				case *ast.SelectorExpr:
					if f.Sel.Name == "PathEnclosingInterval" && (fd == nil || fd.Name.Name != "enclosingPath") {
						t.Errorf("%s: call of PathEnclosingInterval outside enclosingPath", fset.Position(call.Pos()))
					}
				}
				return true
			})
		}
	}
}

// TestPipeLines checks that the go command output reader reads to the end
// past a line longer than any buffer, so the go command never blocks on
// the pipe, and that it cuts a very long line.
func TestPipeLines(t *testing.T) {
	r, w := io.Pipe()
	long := strings.Repeat("x", 200<<10)
	huge := strings.Repeat("y", 3<<20)
	go func() {
		_, _ = io.WriteString(w, "first\n"+long+"\n\n"+huge+"\nafter\nlast")
		_ = w.Close()
	}()
	var got []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		pipeLines(r, func(s string) { got = append(got, s) })
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("pipeLines did not read to the end")
	}
	want := []string{"first", long, "", huge[:maxLogLine], "after", "last"}
	if len(got) != len(want) {
		t.Fatalf("got %d lines, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d: got %d bytes %.20q, want %d bytes %.20q", i, len(got[i]), got[i], len(want[i]), want[i])
		}
	}
}

// TestLensCommandLifetime checks that a test run from a lens is killed with
// its test binary when the session ends, and that a second run of the same
// lens is refused while the first one runs.
func TestLensCommandLifetime(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	pidFile := filepath.Join(t.TempDir(), "pid")
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/hang\n\ngo 1.22\n",
		"h/h_test.go": `package h

import (
	"os"
	"strconv"
	"testing"
)

func TestHang(t *testing.T) {
	os.WriteFile(os.Getenv("GOPLZ_PIDFILE"), []byte(strconv.Itoa(os.Getpid())), 0o644)
	select {}
}
`,
	})
	c := startServer(t, append(env, "GOPLZ_PIDFILE="+pidFile))
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	run := map[string]any{"command": "gopls.run_tests", "arguments": []any{map[string]any{"URI": pathURI(filepath.Join(dir, "h", "h_test.go")), "Tests": []string{"TestHang"}}}}
	if e := c.callErr("workspace/executeCommand", run); e != "" {
		t.Fatal(e)
	}
	var pid int
	for end := time.Now().Add(2 * time.Minute); pid == 0; time.Sleep(50 * time.Millisecond) {
		if b, err := os.ReadFile(pidFile); err == nil && len(b) > 0 {
			pid, _ = strconv.Atoi(string(b))
		}
		if time.Now().After(end) {
			t.Fatal("the test binary did not start")
		}
	}
	defer syscall.Kill(pid, syscall.SIGKILL)
	if e := c.callErr("workspace/executeCommand", run); !strings.Contains(e, "already running") {
		t.Errorf("second run: got error %q, want a refusal", e)
	}
	// The same lens with its arguments in another JSON form is the same run.
	again := map[string]any{"command": "gopls.run_tests", "arguments": []any{map[string]any{"Tests": []string{"TestHang"}, "Benchmarks": []string{}, "URI": pathURI(filepath.Join(dir, "h", "h_test.go"))}}}
	if e := c.callErr("workspace/executeCommand", again); !strings.Contains(e, "already running") {
		t.Errorf("second run, other JSON: got error %q, want a refusal", e)
	}
	c.call("shutdown", nil)
	_ = c.w.write(message{JSONRPC: "2.0", Method: "exit"})
	for end := time.Now().Add(20 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the test binary runs on after the session ended")
		}
	}
}

// TestEnclosingPath checks enclosingPath against PathEnclosingInterval on
// the whole file at every offset of files with comments, doc comments,
// grouped declarations, declarations on one line and a syntax error.
func TestEnclosingPath(t *testing.T) {
	for _, src := range []string{
		"package p\n\n// doc\nfunc f(a int) int { return a + 1 } // tail\n\nvar (\n\tx = 1\n\ty = []int{2}\n)\n\ntype T struct{ A int }\n\nfunc (T) m() {\n\tif x > 0 {\n\t\t_ = func() {}\n\t}\n}\n",
		"package p\nimport \"fmt\"\nfunc g() { fmt.Println(\"a\") }\nfunc h() {\n",
		"// Package p.\npackage p // after\n\nimport \"os\"\n\n/* a */ var a = 1 /* b */; var b = 2\n// c\n\n// d\nfunc d() {}\nconst c = 3\n\ntype E int\nfunc (E) f() { _ = os.Args }\n// end\n",
	} {
		fset := token.NewFileSet()
		af, _ := parser.ParseFile(fset, "p.go", src, parser.ParseComments|parser.AllErrors)
		tf := fset.File(af.Pos())
		for off := 0; off <= tf.Size(); off++ {
			pos := tf.Pos(off)
			want, _ := astutil.PathEnclosingInterval(af, pos, pos)
			got, _ := enclosingPath(af, pos)
			if len(got) != len(want) {
				t.Fatalf("%q at %d: got %d nodes, want %d", src, off, len(got), len(want))
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("%q at %d: node %d is %T, want %T", src, off, i, got[i], want[i])
				}
			}
		}
	}
}
