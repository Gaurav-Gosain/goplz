package goplz

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCodeLenses compares the code lenses of a test file with the reply of
// gopls 0.24, with the "test" lens on and off. Two lenses differ on
// purpose: gopls offers "run test" on the method X.TestM and on Testé
// (a lower-case letter after Test), and go test runs neither.
// Then it runs the commands: run_tests reports one of two tests failed,
// go generate runs the directive, and a file with unsaved changes stops a
// command with the gopls error.
func TestCodeLenses(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const src = "package p\n\nimport (\n\t\"testing\"\n\tT2 \"testing\"\n)\n\n//go:generate echo hi\n\nfunc TestA(t *testing.T) {}\n\nfunc Testable(t *testing.T) {}\n\nfunc TestÄ(t *testing.T) {}\n\nfunc Test(t *T2.T) {}\n\nfunc BenchmarkB(b *testing.B) {}\n\nfunc TestNot(t testing.T) {}\n\nfunc TestTwo(t, u *testing.T) {}\n\nfunc (x X) TestM(t *testing.T) {}\n\ntype X int\n\n//go:generate echo second\n\nfunc Testé(t *testing.T) {}\n"
	dir := writeTree(t, map[string]string{
		"go.mod":      "module example.com/c\n\ngo 1.22\n",
		"p.go":        "package p\n",
		"p_test.go":   src,
		"r/r_test.go": "package r\n\nimport \"testing\"\n\nfunc TestPass(t *testing.T) {}\n\nfunc TestFail(t *testing.T) { t.Fatal(\"no\") }\n",
		"g/g.go":      "package g\n\n//go:generate go env -json GOOS\n//go:generate go run ./mk\n",
		"g/mk/mk.go":  "package main\n\nimport \"os\"\n\nfunc main() { os.WriteFile(\"gen.txt\", []byte(\"x\"), 0o644) }\n",
	})
	f := filepath.Join(dir, "p_test.go")
	lenses := func(testLens bool) string {
		c := startServer(t, env)
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{},
			"initializationOptions": map[string]any{"codelenses": map[string]bool{"test": testLens}}})
		var ls []struct {
			Range   lspRange
			Command struct {
				Title, Command string
				Arguments      []json.RawMessage
			}
		}
		if err := json.Unmarshal(c.call("textDocument/codeLens", map[string]any{"textDocument": map[string]any{"uri": pathURI(f)}}), &ls); err != nil {
			t.Fatal(err)
		}
		var l []string
		for _, x := range ls {
			args, _ := json.Marshal(x.Command.Arguments) // raw: the server's key order
			l = append(l, fmt.Sprintf("%d:%d-%d:%d %s %s %s", x.Range.Start.Line, x.Range.Start.Character, x.Range.End.Line, x.Range.End.Character,
				x.Command.Title, x.Command.Command, strings.ReplaceAll(string(args), pathURI(dir), "DIR")))
		}
		return strings.Join(l, "\n")
	}
	const wantOn = "0:0-0:0 run file benchmarks gopls.run_tests [{\"URI\":\"DIR/p_test.go\",\"Tests\":null,\"Benchmarks\":[\"BenchmarkB\"]},{\"source\":\"codelens\"}]\n7:0-7:13 run go generate ./... gopls.generate [{\"Dir\":\"DIR\",\"Recursive\":true},{\"source\":\"codelens\"}]\n7:0-7:13 run go generate gopls.generate [{\"Dir\":\"DIR\",\"Recursive\":false},{\"source\":\"codelens\"}]\n9:0-9:0 run test gopls.run_tests [{\"URI\":\"DIR/p_test.go\",\"Tests\":[\"TestA\"],\"Benchmarks\":null},{\"source\":\"codelens\"}]\n13:0-13:0 run test gopls.run_tests [{\"URI\":\"DIR/p_test.go\",\"Tests\":[\"TestÄ\"],\"Benchmarks\":null},{\"source\":\"codelens\"}]\n15:0-15:0 run test gopls.run_tests [{\"URI\":\"DIR/p_test.go\",\"Tests\":[\"Test\"],\"Benchmarks\":null},{\"source\":\"codelens\"}]\n17:0-17:0 run benchmark gopls.run_tests [{\"URI\":\"DIR/p_test.go\",\"Tests\":null,\"Benchmarks\":[\"BenchmarkB\"]},{\"source\":\"codelens\"}]"
	if got := lenses(true); got != wantOn {
		t.Errorf("lenses with the test lens on:\n got %s\nwant %s", got, wantOn)
	}
	const wantOff = "7:0-7:13 run go generate ./... gopls.generate [{\"Dir\":\"DIR\",\"Recursive\":true},{\"source\":\"codelens\"}]\n7:0-7:13 run go generate gopls.generate [{\"Dir\":\"DIR\",\"Recursive\":false},{\"source\":\"codelens\"}]"
	if got := lenses(false); got != wantOff {
		t.Errorf("lenses with the test lens off:\n got %s\nwant %s", got, wantOff)
	}

	c := startServer(t, env)
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	waitShown := func(prefix string) string {
		t.Helper()
		for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			c.mu.Lock()
			for _, m := range c.shown {
				if strings.HasPrefix(m, prefix) {
					c.mu.Unlock()
					return m
				}
			}
			c.mu.Unlock()
		}
		t.Fatalf("no message %q; shown: %q", prefix, c.shown)
		return ""
	}
	rt := filepath.Join(dir, "r", "r_test.go")
	c.call("workspace/executeCommand", map[string]any{"command": "gopls.run_tests", "arguments": []any{map[string]any{"URI": pathURI(rt), "Tests": []string{"TestPass", "TestFail"}}, map[string]string{"source": "codelens"}}})
	if m := waitShown("1 / 2 tests failed"); !strings.Contains(m, "--- FAIL: TestFail") {
		t.Errorf("run_tests: the message has no go test output:\n%s", m)
	}
	c.call("workspace/executeCommand", map[string]any{"command": "gopls.run_tests", "arguments": []any{map[string]any{"URI": pathURI(rt), "Tests": []string{"TestPass"}}}})
	waitShown("all tests passed")

	gdir := filepath.Join(dir, "g")
	c.call("workspace/executeCommand", map[string]any{"command": "gopls.generate", "arguments": []any{map[string]any{"Dir": pathURI(gdir), "Recursive": false}}})
	for end := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(gdir, "gen.txt")); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("go generate did not write gen.txt; shown: %q", c.shown)
		}
	}

	// A command runs only in a workspace folder: with no file path it
	// would run in the daemon's directory, with "file:///" in /.
	tests := func(uri string) map[string]any {
		return map[string]any{"command": "gopls.run_tests", "arguments": []any{map[string]any{"URI": uri, "Tests": []string{"TestPass"}}}}
	}
	generate := func(uri string) map[string]any {
		return map[string]any{"command": "gopls.generate", "arguments": []any{map[string]any{"Dir": uri, "Recursive": false}}}
	}
	for _, w := range []struct {
		args map[string]any
		want string
	}{
		{tests(""), "is not a file URI"},
		{tests("untitled:Untitled-1"), "is not a file URI"},
		{tests("file://"), "is not a file URI"},
		{tests("file:///"), "is not inside a workspace folder"},
		{tests(pathURI(filepath.Join(filepath.Dir(dir), "x_test.go"))), "is not inside a workspace folder"},
		{generate(""), "is not a file URI"},
		{generate("file://"), "is not a file URI"},
		{generate("file:///"), "is not inside a workspace folder"},
		{generate(pathURI(filepath.Dir(dir))), "is not inside a workspace folder"},
	} {
		if e := c.callErr("workspace/executeCommand", w.args); !strings.Contains(e, w.want) {
			t.Errorf("%v: got error %q, want %q", w.args, e, w.want)
		}
	}
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(rt), "languageId": "go", "version": 1, "text": "package r\n// edited\n"}})
	if e := c.callErr("workspace/executeCommand", map[string]any{"command": "gopls.run_tests", "arguments": []any{map[string]any{"URI": pathURI(rt), "Tests": []string{"TestPass"}}}}); !strings.HasPrefix(e, "All files must be saved first") {
		t.Errorf("run_tests with an unsaved file: got error %q", e)
	}
}
