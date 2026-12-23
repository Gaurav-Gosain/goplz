package goplz

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	goimporter "go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/tools/go/gcexportdata"
)

// The worker process (goplz -check) answers a check whose inputs did not
// change from a cache on disk. A daemon ran 800 to 1100 checks an hour
// from source with nobody editing. Each test first shows a warm hit for
// unchanged inputs, then a miss with the right result for a changed one.

// countChecks counts the type checks of packages (check1 starts).
func countChecks(t *testing.T) *atomic.Int32 {
	t.Helper()
	n := new(atomic.Int32)
	hook := func(_ int, start bool) {
		if start {
			n.Add(1)
		}
	}
	old := onCheck.Swap(&hook)
	t.Cleanup(func() { onCheck.Store(old) })
	return n
}

// workerFixture is a module with package p, which has a type error, and
// its dep q.
func workerFixture(t *testing.T) (dir, pFile, qFile string, checks *atomic.Int32) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir = writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"p/p.go": "package p\n\nimport \"example.com/m/q\"\n\nvar X int = q.S\n",
		"q/q.go": "package q\n\nvar S = \"s\"\n",
	})
	return dir, filepath.Join(dir, "p", "p.go"), filepath.Join(dir, "q", "q.go"), countChecks(t)
}

// serveCheck runs one goplz -check on req, as the daemon sends it: JSON in,
// JSON out.
func serveCheck(t *testing.T, req CheckRequest) CheckResult {
	t.Helper()
	in, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := ServeCheck(bytes.NewReader(in), &out); err != nil {
		t.Fatalf("goplz -check: %v", err)
	}
	var res CheckResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func resultHas(res CheckResult, sub string) bool {
	for _, d := range res.Diags {
		if strings.Contains(d.Msg, sub) {
			return true
		}
	}
	return false
}

// hitThenMiss runs req twice and wants no type check the second time;
// then it calls change and runs mk() once more, and wants a type check.
// It returns the last result.
func hitThenMiss(t *testing.T, checks *atomic.Int32, req CheckRequest, change func(), mk func() CheckRequest) CheckResult {
	t.Helper()
	first := serveCheck(t, req)
	n := checks.Load()
	if again := serveCheck(t, req); checks.Load() != n {
		t.Errorf("unchanged inputs: %d type checks, want 0", checks.Load()-n)
	} else if !reflect.DeepEqual(again, first) {
		t.Errorf("unchanged inputs: %v, want %v", again, first)
	}
	change()
	n = checks.Load()
	res := serveCheck(t, mk())
	if checks.Load() == n {
		t.Errorf("changed inputs: no type check, want one")
	}
	return res
}

// entries lists the files of the check cache under XDG_CACHE_HOME.
func cacheEntries(t *testing.T) []string {
	t.Helper()
	root := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "goplz")
	var entries []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(p, "check-") && !strings.HasPrefix(d.Name(), ".tmp") {
			entries = append(entries, p)
		}
		return nil
	})
	return entries
}

// TestWorkerCacheSecondCheck: two identical goplz -check calls. The second
// does no type check and gives the same result.
func TestWorkerCacheSecondCheck(t *testing.T) {
	env := testEnv(t)
	_, pFile, _, checks := workerFixture(t)
	req := CheckRequest{File: pFile, Env: env, Overlays: map[string]string{}, Exports: map[string]listed{}}
	first := serveCheck(t, req)
	if !resultHas(first, "cannot use") {
		t.Fatalf("first check: diagnostics %v, want the type error", first.Diags)
	}
	n := checks.Load()
	second := serveCheck(t, req)
	if d := checks.Load() - n; d != 0 {
		t.Errorf("the second identical check ran %d type checks, want 0", d)
	}
	if !reflect.DeepEqual(first, second) {
		t.Errorf("second result %v, want %v", second, first)
	}
}

// TestWorkerCacheMisses: each changed input makes the check run again: an
// unsaved document, the go flags (build tags), and the source of a dep.
func TestWorkerCacheMisses(t *testing.T) {
	env := testEnv(t)
	_, pFile, qFile, checks := workerFixture(t)
	req := func(env []string, overlays map[string]string) CheckRequest {
		return CheckRequest{File: pFile, Env: env, Overlays: overlays, Exports: map[string]listed{}}
	}
	serveCheck(t, req(env, map[string]string{}))
	again := func(what string, r CheckRequest) CheckResult {
		t.Helper()
		n := checks.Load()
		res := serveCheck(t, r)
		if checks.Load() == n {
			t.Errorf("%s: no type check, want one", what)
		}
		return res
	}
	res := again("an unsaved document", req(env, map[string]string{pFile: "package p\n\nimport \"example.com/m/q\"\n\nvar X string = q.S\n"}))
	if resultHas(res, "cannot use") {
		t.Errorf("an unsaved document: diagnostics %v, want none", res.Diags)
	}
	again("build tags", req(append(env[:len(env):len(env)], "GOFLAGS=-tags=other"), map[string]string{}))
	if err := os.WriteFile(qFile, []byte("package q\n\nvar S = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res = again("a dep with new source", req(env, map[string]string{}))
	if resultHas(res, "cannot use") {
		t.Errorf("a dep with new source: diagnostics %v, want none", res.Diags)
	}
}

// TestWorkerCacheBadEntry: a damaged entry on disk is not an answer: the
// check runs and gives the right result, with no error.
func TestWorkerCacheBadEntry(t *testing.T) {
	env := testEnv(t)
	_, pFile, _, checks := workerFixture(t)
	req := CheckRequest{File: pFile, Env: env, Overlays: map[string]string{}, Exports: map[string]listed{}}
	first := serveCheck(t, req)
	entries := cacheEntries(t)
	if len(entries) == 0 {
		t.Fatalf("no check entry after a check")
	}
	for _, p := range entries {
		if err := os.WriteFile(p, []byte("{\"V\":1,\"Key\":"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	n := checks.Load()
	second := serveCheck(t, req)
	if checks.Load() == n {
		t.Errorf("a damaged entry answered the check")
	}
	if !reflect.DeepEqual(first, second) {
		t.Errorf("after a damaged entry: %v, want %v", second, first)
	}
}

// TestWorkerCacheNoResult: an entry with a valid envelope and no result is
// not an answer.
func TestWorkerCacheNoResult(t *testing.T) {
	env := testEnv(t)
	_, pFile, _, checks := workerFixture(t)
	req := CheckRequest{File: pFile, Env: env, Overlays: map[string]string{}, Exports: map[string]listed{}}
	first := serveCheck(t, req)
	entries := cacheEntries(t)
	if len(entries) == 0 {
		t.Fatalf("no check entry after a check")
	}
	for _, p := range entries {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		for k := range m {
			if k != "V" && k != "Key" {
				delete(m, k)
			}
		}
		b, _ = json.Marshal(m)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	n := checks.Load()
	if second := serveCheck(t, req); checks.Load() == n || !reflect.DeepEqual(first, second) {
		t.Errorf("an entry without a result: %d type checks, result %v; want a check and %v", checks.Load()-n, second, first)
	}
}

// TestWorkerCacheTransitive: p imports q, and q exposes a type of r. A
// change of r alone, with q's source the same, makes the check of p run
// again and gives its new errors.
func TestWorkerCacheTransitive(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	checks := countChecks(t)
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"p/p.go": "package p\n\nimport \"example.com/m/q\"\n\nvar X int = q.V\n",
		"q/q.go": "package q\n\nimport \"example.com/m/r\"\n\nvar V r.T\n",
		"r/r.go": "package r\n\ntype T = int\n",
	})
	pFile, rFile := filepath.Join(dir, "p", "p.go"), filepath.Join(dir, "r", "r.go")
	req := func() CheckRequest {
		return CheckRequest{File: pFile, Env: env, Overlays: map[string]string{}, Exports: map[string]listed{}}
	}
	res := hitThenMiss(t, checks, req(), func() {
		if err := os.WriteFile(rFile, []byte("package r\n\ntype T = string\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}, req)
	if !resultHas(res, "cannot use") {
		t.Errorf("after a change of r: %v, want the type error in p", res.Diags)
	}
}

// TestWorkerCacheSameSizeRewrite: a dep rewritten with text of the same
// size and its old modification time still counts as a change.
func TestWorkerCacheSameSizeRewrite(t *testing.T) {
	env := testEnv(t)
	_, pFile, qFile, checks := workerFixture(t)
	req := func() CheckRequest {
		return CheckRequest{File: pFile, Env: env, Overlays: map[string]string{}, Exports: map[string]listed{}}
	}
	res := hitThenMiss(t, checks, req(), func() {
		fi, err := os.Stat(qFile)
		if err != nil {
			t.Fatal(err)
		}
		// "s" and 1 differ; the padding keeps the size.
		if err := os.WriteFile(qFile, []byte("package q\n\nvar S = 1  \n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(qFile, fi.ModTime(), fi.ModTime()); err != nil {
			t.Fatal(err)
		}
	}, req)
	if resultHas(res, "cannot use") {
		t.Errorf("after a same-size rewrite of q: %v, want no error", res.Diags)
	}
}

// writeExportFile type checks src as package path (no imports) and writes
// its export data to a new file in dir.
func writeExportFile(t *testing.T, dir, path, src string) string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "q.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := (&types.Config{Importer: goimporter.Default()}).Check(path, fset, []*ast.File{f}, nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.CreateTemp(dir, "export-*")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if err := gcexportdata.Write(out, fset, pkg); err != nil {
		t.Fatal(err)
	}
	return out.Name()
}

// pMeta is the meta of package p of the fixture, as the daemon sends it.
func pMeta(dir, pFile string) *pkgMeta {
	return &pkgMeta{ID: "example.com/m/p", Path: "example.com/m/p", Name: "p", Dir: filepath.Dir(pFile),
		Files: []string{pFile}, Root: dir, GoVersion: "go1.22"}
}

// TestWorkerCacheExportSnapshot: the daemon sends an export of q in which
// S is a string, while q on disk has S as an int. A later request with a
// new export of q (S an int) must agree with a cold check. So must one
// that names the first export file after it was rewritten.
func TestWorkerCacheExportSnapshot(t *testing.T) {
	env := testEnv(t)
	dir, pFile, qFile, checks := workerFixture(t)
	if err := os.WriteFile(qFile, []byte("package q\n\nvar S = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	exps := t.TempDir()
	asString := writeExportFile(t, exps, "example.com/m/q", "package q\n\nvar S = \"s\"\n")
	asInt := writeExportFile(t, exps, "example.com/m/q", "package q\n\nvar S = 1\n")
	req := func(export string) CheckRequest {
		return CheckRequest{File: pFile, Env: env, Overlays: map[string]string{}, Pkgs: []*pkgMeta{pMeta(dir, pFile)},
			Exports: map[string]listed{"example.com/m/q": {Export: export, Dir: filepath.Dir(qFile), Name: "q", GoFiles: []string{"q.go"}}}}
	}
	if res := serveCheck(t, req(asString)); !resultHas(res, "cannot use") {
		t.Fatalf("with the string export: %v, want the type error", res.Diags)
	}
	if res := hitThenMiss(t, checks, req(asString), func() {}, func() CheckRequest { return req(asInt) }); resultHas(res, "cannot use") {
		t.Errorf("with a new export of q: %v, want no error", res.Diags)
	}
	// The first export file, rewritten in place with the int version.
	b, err := os.ReadFile(asInt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(asString, b, 0o644); err != nil {
		t.Fatal(err)
	}
	n := checks.Load()
	if res := serveCheck(t, req(asString)); checks.Load() == n || resultHas(res, "cannot use") {
		t.Errorf("with the first export file rewritten: %d type checks, %v; want a check and no error", checks.Load()-n, res.Diags)
	}
}

// TestWorkerCacheFallbackOverlay: no export of q and no Source list: the
// check reads q from source, with its unsaved document. A change of that
// document alone is a change.
func TestWorkerCacheFallbackOverlay(t *testing.T) {
	env := testEnv(t)
	_, pFile, qFile, checks := workerFixture(t)
	qText := "package q\n\nvar S = \"t\"\n"
	req := func() CheckRequest {
		return CheckRequest{File: pFile, Env: env, Overlays: map[string]string{qFile: qText}, Exports: map[string]listed{}}
	}
	res := hitThenMiss(t, checks, req(), func() { qText = "package q\n\nvar S = 2\n" }, req)
	if resultHas(res, "cannot use") {
		t.Errorf("after the unsaved change of q: %v, want no error", res.Diags)
	}
}

// TestWorkerCacheModuleOverlay: q is in the module cache and has an unsaved
// document (Source names it). A change of that document is a change: a
// directory in the module cache does not fix the content.
func TestWorkerCacheModuleOverlay(t *testing.T) {
	env := testEnv(t)
	dir, pFile, _, checks := workerFixture(t)
	modcache := t.TempDir()
	qDir := filepath.Join(modcache, "example.com", "q@v1.0.0")
	if err := os.MkdirAll(qDir, 0o755); err != nil {
		t.Fatal(err)
	}
	qFile := filepath.Join(qDir, "q.go")
	if err := os.WriteFile(qFile, []byte("package q\n\nvar S = \"s\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pText := "package p\n\nimport \"example.com/q\"\n\nvar X int = q.S\n"
	env = append(env[:len(env):len(env)], "GOMODCACHE="+modcache)
	qText := "package q\n\nvar S = \"t\"\n"
	req := func() CheckRequest {
		return CheckRequest{File: pFile, Env: env, Overlays: map[string]string{pFile: pText, qFile: qText}, Pkgs: []*pkgMeta{pMeta(dir, pFile)},
			Exports: map[string]listed{"example.com/q": {Dir: qDir, Name: "q", GoFiles: []string{"q.go"}}}, Source: []string{"example.com/q"}}
	}
	res := hitThenMiss(t, checks, req(), func() { qText = "package q\n\nvar S = 2\n" }, req)
	if resultHas(res, "cannot use") {
		t.Errorf("after the unsaved change of q in the module cache: %v, want no error", res.Diags)
	}
}

// TestWorkerCacheAddedImport: the unsaved document of q imports r, which
// q on disk does not; the listing of q has no r. A change of r alone is a
// change.
func TestWorkerCacheAddedImport(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	checks := countChecks(t)
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"p/p.go": "package p\n\nimport \"example.com/m/q\"\n\nvar X int = q.S\n",
		"q/q.go": "package q\n\nvar S = 1\n",
		"r/r.go": "package r\n\nvar X = 1\n",
	})
	pFile, qFile, rFile := filepath.Join(dir, "p", "p.go"), filepath.Join(dir, "q", "q.go"), filepath.Join(dir, "r", "r.go")
	req := func() CheckRequest {
		return CheckRequest{File: pFile, Env: env, Exports: map[string]listed{},
			Overlays: map[string]string{qFile: "package q\n\nimport \"example.com/m/r\"\n\nvar S = r.X\n"}}
	}
	res := hitThenMiss(t, checks, req(), func() {
		if err := os.WriteFile(rFile, []byte("package r\n\nvar X = \"s\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}, req)
	if !resultHas(res, "cannot use") {
		t.Errorf("after a change of r: %v, want the type error in p", res.Diags)
	}
}

// TestWorkerCacheTemporaryRewrite: p.go holds A, is B while the check
// reads it, and is A again after. The result of B is not the result of A.
func TestWorkerCacheTemporaryRewrite(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"p/p.go": "package p\n\nvar X int = 1\n",
	})
	pFile := filepath.Join(dir, "p", "p.go")
	const a, b = "package p\n\nvar X int = 1\n", "package p\n\nvar X int = \"b\"\n"
	var armed atomic.Bool
	armed.Store(true)
	var checks atomic.Int32
	ch := func(_ int, start bool) {
		if start {
			checks.Add(1)
			if armed.Load() {
				_ = os.WriteFile(pFile, []byte(b), 0o644)
			}
		}
	}
	ph := func(*pkgMeta) {
		if armed.CompareAndSwap(true, false) {
			_ = os.WriteFile(pFile, []byte(a), 0o644)
		}
	}
	oc, op := onCheck.Swap(&ch), onParsed.Swap(&ph)
	t.Cleanup(func() { onCheck.Store(oc); onParsed.Store(op) })
	req := CheckRequest{File: pFile, Env: env, Overlays: map[string]string{}, Pkgs: []*pkgMeta{pMeta(dir, pFile)}, Exports: map[string]listed{}}
	serveCheck(t, req) // reads B
	if res := serveCheck(t, req); resultHas(res, "cannot use") {
		t.Errorf("with p.go at A: %v, want no error (the result of B)", res.Diags)
	}
}

// TestWorkerCacheReadFailure: a check that could not read one of its
// files (an error other than a missing file) keeps nothing.
func TestWorkerCacheReadFailure(t *testing.T) {
	env := testEnv(t)
	_, pFile, _, checks := workerFixture(t)
	old := workerReadFile
	t.Cleanup(func() { workerReadFile = old })
	workerReadFile = func(p string) ([]byte, error) {
		if p == pFile {
			return nil, errors.New("injected read error")
		}
		return old(p)
	}
	req := CheckRequest{File: pFile, Env: env, Overlays: map[string]string{}, Exports: map[string]listed{}}
	serveCheck(t, req)
	if e := cacheEntries(t); len(e) != 0 {
		t.Errorf("after a failed read: entries %v, want none", e)
	}
	workerReadFile = old
	n := checks.Load()
	if res := serveCheck(t, req); checks.Load() == n || !resultHas(res, "cannot use") {
		t.Errorf("after the read works: %d type checks, %v; want a check and the type error", checks.Load()-n, res.Diags)
	}
}

// TestWorkerCachePath: the same package ID with another import path is
// another check (go/types gets the path, and analyzers read it).
func TestWorkerCachePath(t *testing.T) {
	env := testEnv(t)
	dir, pFile, _, checks := workerFixture(t)
	req := func(path string) CheckRequest {
		m := pMeta(dir, pFile)
		m.Path = path
		return CheckRequest{File: pFile, Env: env, Overlays: map[string]string{}, Pkgs: []*pkgMeta{m}, Exports: map[string]listed{}}
	}
	hitThenMiss(t, checks, req("example.com/m/p"), func() {}, func() CheckRequest { return req("example.com/m/p2") })
}

// TestWorkerCacheLastGOARCH: the environment counts as the go command reads
// it: the last of two GOARCH settings.
func TestWorkerCacheLastGOARCH(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	checks := countChecks(t)
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"p/p.go": "package p\n\nconst C = 1 << 40\n\nvar X int = C\n",
	})
	pFile := filepath.Join(dir, "p", "p.go")
	req := func(archs ...string) CheckRequest {
		e := env[:len(env):len(env)]
		for _, a := range archs {
			e = append(e, "GOARCH="+a)
		}
		return CheckRequest{File: pFile, Env: e, Overlays: map[string]string{}, Pkgs: []*pkgMeta{pMeta(dir, pFile)}, Exports: map[string]listed{}}
	}
	res := hitThenMiss(t, checks, req("386", "amd64"), func() {}, func() CheckRequest { return req("amd64", "386") })
	if !resultHas(res, "overflows") {
		t.Errorf("GOARCH 386 last: %v, want the overflow of int", res.Diags)
	}
}

// TestWorkerCachePartialAnalysis: a check whose analyzers failed keeps
// nothing: the next check runs them again.
func TestWorkerCachePartialAnalysis(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	checks := countChecks(t)
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"p/p.go": "package p\n\nfunc F() int { return 1 }\n",
	})
	pFile := filepath.Join(dir, "p", "p.go")
	fail := func(string) { panic("injected analyzer failure") }
	old := onAnalyzerRun.Swap(&fail)
	req := CheckRequest{File: pFile, Env: env, Overlays: map[string]string{}, Pkgs: []*pkgMeta{pMeta(dir, pFile)}, Exports: map[string]listed{}}
	serveCheck(t, req)
	onAnalyzerRun.Store(old)
	n := checks.Load()
	serveCheck(t, req)
	if checks.Load() == n {
		t.Errorf("after failed analyzers: no type check, want one")
	}
}

// TestWorkerCacheBatchResolution: one batch checks a and b, two modules
// that both replace example.com/q with ../q1. A lookup must resolve q as
// the check did, from b: when b's replacement goes to ../q2, the check of
// b runs again and gives the error of q2.
func TestWorkerCacheBatchResolution(t *testing.T) {
	env := append(testEnv(t), "GOWORK=off")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	checks := countChecks(t)
	mod := func(name, q string) string {
		return "module example.com/" + name + "\n\ngo 1.22\n\nrequire example.com/q v0.0.0\n\nreplace example.com/q => " + q + "\n"
	}
	dir := writeTree(t, map[string]string{
		"a/go.mod":  mod("a", "../q1"),
		"a/a.go":    "package a\n\nvar A = 1\n",
		"b/go.mod":  mod("b", "../q1"),
		"b/b.go":    "package b\n\nimport \"example.com/q\"\n\nvar X int = q.S\n",
		"q1/go.mod": "module example.com/q\n\ngo 1.22\n",
		"q1/q.go":   "package q\n\nvar S = 1\n",
		"q2/go.mod": "module example.com/q\n\ngo 1.22\n",
		"q2/q.go":   "package q\n\nvar S = \"s\"\n",
	})
	meta := func(name string) *pkgMeta {
		d := filepath.Join(dir, name)
		return &pkgMeta{ID: "example.com/" + name, Path: "example.com/" + name, Name: name, Dir: d,
			Files: []string{filepath.Join(d, name+".go")}, Root: d, GoVersion: "go1.22"}
	}
	req := func() CheckRequest {
		return CheckRequest{File: filepath.Join(dir, "a", "a.go"), Env: env, Overlays: map[string]string{},
			Pkgs: []*pkgMeta{meta("a"), meta("b")}, Exports: map[string]listed{}}
	}
	res := hitThenMiss(t, checks, req(), func() {
		if err := os.WriteFile(filepath.Join(dir, "b", "go.mod"), []byte(mod("b", "../q2")), 0o644); err != nil {
			t.Fatal(err)
		}
	}, req)
	if !resultHas(res, "cannot use") {
		t.Errorf("b with q2: %v, want the type error", res.Diags)
	}
}

// TestWorkerCacheRestoredExport: the daemon names an export file of q with
// no source directory, and the file is gone: p has an import error. With
// the file back at the same path, the same request checks clean.
func TestWorkerCacheRestoredExport(t *testing.T) {
	env := testEnv(t)
	dir, pFile, _, _ := workerFixture(t)
	exps := t.TempDir()
	exp := writeExportFile(t, exps, "example.com/m/q", "package q\n\nvar S = 1\n")
	aside := exp + ".aside"
	if err := os.Rename(exp, aside); err != nil {
		t.Fatal(err)
	}
	req := CheckRequest{File: pFile, Env: env, Overlays: map[string]string{}, Pkgs: []*pkgMeta{pMeta(dir, pFile)},
		Exports: map[string]listed{"example.com/m/q": {Export: exp, Name: "q"}}}
	if res := serveCheck(t, req); len(res.Diags) == 0 {
		t.Fatalf("with the export gone: no diagnostics, want an import error")
	}
	if err := os.Rename(aside, exp); err != nil {
		t.Fatal(err)
	}
	if res := serveCheck(t, req); len(res.Diags) != 0 {
		t.Errorf("with the export back: %v, want none", res.Diags)
	}
}

// TestWorkerCacheEmptyLastGOARCH: an empty last GOARCH. The checker takes
// its sizes from the last GOARCH that is set, so the two requests check
// for amd64 and for 386.
func TestWorkerCacheEmptyLastGOARCH(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	checks := countChecks(t)
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"p/p.go": "package p\n\nconst C = 1 << 40\n\nvar X int = C\n",
	})
	pFile := filepath.Join(dir, "p", "p.go")
	req := func(arch string) CheckRequest {
		e := append(env[:len(env):len(env)], "GOARCH="+arch, "GOARCH=")
		return CheckRequest{File: pFile, Env: e, Overlays: map[string]string{}, Pkgs: []*pkgMeta{pMeta(dir, pFile)}, Exports: map[string]listed{}}
	}
	res := hitThenMiss(t, checks, req("amd64"), func() {}, func() CheckRequest { return req("386") })
	if !resultHas(res, "overflows") {
		t.Errorf("386 before an empty GOARCH: %v, want the overflow of int", res.Diags)
	}
}

// TestWorkerCacheLookupListings: a lookup lists q from b, as the entry
// says, and then misses on a changed file. The check that follows must
// list q as a cold check does: the import moved from b to a, and a
// replaces q with another copy.
func TestWorkerCacheLookupListings(t *testing.T) {
	env := append(testEnv(t), "GOWORK=off")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	checks := countChecks(t)
	mod := func(name, q string) string {
		return "module example.com/" + name + "\n\ngo 1.22\n\nrequire example.com/q v0.0.0\n\nreplace example.com/q => " + q + "\n"
	}
	const uses = "\n\nimport \"example.com/q\"\n\nvar X string = q.S\n"
	dir := writeTree(t, map[string]string{
		"a/go.mod":  mod("a", "../q1"),
		"a/a.go":    "package a\n\nvar A = 1\n",
		"b/go.mod":  mod("b", "../q2"),
		"b/b.go":    "package b" + uses,
		"q1/go.mod": "module example.com/q\n\ngo 1.22\n",
		"q1/q.go":   "package q\n\nvar S = 1\n",
		"q2/go.mod": "module example.com/q\n\ngo 1.22\n",
		"q2/q.go":   "package q\n\nvar S = \"s\"\n",
	})
	meta := func(name string) *pkgMeta {
		d := filepath.Join(dir, name)
		return &pkgMeta{ID: "example.com/" + name, Path: "example.com/" + name, Name: name, Dir: d,
			Files: []string{filepath.Join(d, name+".go")}, Root: d, GoVersion: "go1.22"}
	}
	req := func() CheckRequest {
		return CheckRequest{File: filepath.Join(dir, "a", "a.go"), Env: env, Overlays: map[string]string{},
			Pkgs: []*pkgMeta{meta("a"), meta("b")}, Exports: map[string]listed{}}
	}
	res := hitThenMiss(t, checks, req(), func() {
		if err := os.WriteFile(filepath.Join(dir, "a", "a.go"), []byte("package a"+uses), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "b", "b.go"), []byte("package b\n\nvar B = 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}, req)
	if !resultHas(res, "cannot use") {
		t.Errorf("a imports q (q1, S an int): %v, want the type error", res.Diags)
	}
	// And a cold check agrees.
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if cold := serveCheck(t, req()); !reflect.DeepEqual(cold, res) {
		t.Errorf("cold check: %v, want %v", cold, res)
	}
}
