package goplz

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

// The worker process (goplz -check) answers a check whose inputs did not
// change from a cache on disk: the file contents with the unsaved
// documents, the go env, and the export data of each dep. A daemon ran
// 800 to 1100 checks an hour from source with nobody editing.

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
	checks = new(atomic.Int32)
	hook := func(_ int, start bool) {
		if start {
			checks.Add(1)
		}
	}
	old := onCheck.Swap(&hook)
	t.Cleanup(func() { onCheck.Store(old) })
	return dir, filepath.Join(dir, "p", "p.go"), filepath.Join(dir, "q", "q.go"), checks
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
// unsaved document, the go flags (build tags), and the export data of a
// dep after its source changed.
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
	res = again("a dep with a new export", req(env, map[string]string{}))
	if resultHas(res, "cannot use") {
		t.Errorf("a dep with a new export: diagnostics %v, want none", res.Diags)
	}
}

// TestWorkerCacheBadEntry: a damaged entry on disk is not an answer: the
// check runs and gives the right result, with no error.
func TestWorkerCacheBadEntry(t *testing.T) {
	env := testEnv(t)
	_, pFile, _, checks := workerFixture(t)
	req := CheckRequest{File: pFile, Env: env, Overlays: map[string]string{}, Exports: map[string]listed{}}
	first := serveCheck(t, req)
	root := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "goplz")
	var entries []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(p, "check-") {
			entries = append(entries, p)
		}
		return nil
	})
	if len(entries) == 0 {
		t.Fatalf("no check entry under %s after a check", root)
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

// TestWorkerCacheTransitive: p imports q, and q exposes a type of r. A
// change of r alone, with q's source the same, makes the check of p run
// again and gives its new errors.
func TestWorkerCacheTransitive(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"p/p.go": "package p\n\nimport \"example.com/m/q\"\n\nvar X int = q.V\n",
		"q/q.go": "package q\n\nimport \"example.com/m/r\"\n\nvar V r.T\n",
		"r/r.go": "package r\n\ntype T = int\n",
	})
	pFile, rFile := filepath.Join(dir, "p", "p.go"), filepath.Join(dir, "r", "r.go")
	req := CheckRequest{File: pFile, Env: env, Overlays: map[string]string{}, Exports: map[string]listed{}}
	if res := serveCheck(t, req); resultHas(res, "cannot use") {
		t.Fatalf("before the change: %v, want no error", res.Diags)
	}
	if err := os.WriteFile(rFile, []byte("package r\n\ntype T = string\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := serveCheck(t, req); !resultHas(res, "cannot use") {
		t.Errorf("after a change of r: %v, want the type error in p", res.Diags)
	}
}

// TestWorkerCacheSameSizeRewrite: a dep rewritten with text of the same
// size and its old modification time still counts as a change.
func TestWorkerCacheSameSizeRewrite(t *testing.T) {
	env := testEnv(t)
	_, pFile, qFile, _ := workerFixture(t)
	req := CheckRequest{File: pFile, Env: env, Overlays: map[string]string{}, Exports: map[string]listed{}}
	if res := serveCheck(t, req); !resultHas(res, "cannot use") {
		t.Fatalf("before the rewrite: %v, want the type error", res.Diags)
	}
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
	if res := serveCheck(t, req); resultHas(res, "cannot use") {
		t.Errorf("after a same-size rewrite of q: %v, want no error", res.Diags)
	}
}
