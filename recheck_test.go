package goplz

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"golang.org/x/tools/cover"
)

// TestCheckReusesUnchangedPackage runs the real -check worker twice. Its
// process exits after each request, so only a persistent result can hit.
// The daemon's timing log excludes workers and skips short checks. Count
// the actual type check with Go's coverage counters instead.
func TestCheckReusesUnchangedPackage(t *testing.T) {
	env := testEnv(t)
	tmp := t.TempDir()
	exe := filepath.Join(tmp, "goplz")
	tool := func(args ...string) {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Env = env
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %v: %v\n%s", args, err, b)
		}
	}
	// The main package too: go 1.27 gives a program no counter files when
	// -coverpkg leaves out its main package.
	tool("build", "-cover", "-covermode=count", "-coverpkg=./...", "-o", exe, "./cmd/goplz")

	// Locate the call rather than pinning this test to a source line.
	src, err := os.ReadFile("check.go")
	if err != nil {
		t.Fatal(err)
	}
	before, _, found := bytes.Cut(src, []byte("conf.Check(meta.Path,"))
	if !found {
		t.Fatal("cannot locate the package type check in check.go")
	}
	line := 1 + bytes.Count(before, []byte("\n"))
	counters := filepath.Join(tmp, "counters")
	profile := filepath.Join(tmp, "coverage.out")
	checks := func() int {
		t.Helper()
		if fs, _ := filepath.Glob(filepath.Join(counters, "covcounters.*")); len(fs) == 0 {
			t.Fatal("the worker wrote no coverage counters")
		}
		tool("tool", "covdata", "textfmt", "-i="+counters, "-o="+profile)
		profiles, err := cover.ParseProfiles(profile)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range profiles {
			if filepath.Base(p.FileName) == "check.go" {
				for _, b := range p.Blocks {
					if b.StartLine <= line && line <= b.EndLine {
						return b.Count
					}
				}
			}
		}
		t.Fatalf("no coverage counter for check.go:%d", line)
		return 0
	}

	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"p/p.go": "package p\n\nimport \"example.com/m/q\"\n\nvar _ = q.S\n\nfunc F() int { return missing }\n",
		"q/q.go": "package q\n\nvar S = 1\n",
	})
	file := filepath.Join(dir, "p", "p.go")
	const pkg = "example.com/m/p"
	// Supply the same metadata as the daemon. The file imports q, so the
	// dependency inputs count too.
	// A body error proves that both workers return full diagnostics.
	req := CheckRequest{
		File:    file,
		Env:     append(env, "XDG_CACHE_HOME="+t.TempDir(), "GOCOVERDIR="+counters),
		Exports: map[string]listed{},
		Pkgs: []*pkgMeta{{
			ID: pkg, Path: pkg, Name: "p", Dir: filepath.Dir(file),
			Files: []string{file}, Root: dir, GoVersion: "go1.22",
		}},
	}
	worker := ExecWorker([]string{exe, "-check"})
	run := func() CheckResult {
		t.Helper()
		if err := os.Mkdir(counters, 0o755); err != nil {
			t.Fatal(err)
		}
		res, err := worker(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	first := run()
	if first.Package != pkg || len(first.Diags) != 1 || first.Diags[0].File != file || first.Diags[0].Source != "compiler" {
		t.Fatalf("unexpected first result: %+v", first)
	}
	if n := checks(); n != 1 {
		t.Fatalf("first -check ran %d type checks, want 1", n)
	}
	// Reset only coverage. Keep the worker's request and cache identical.
	if err := os.Rename(counters, filepath.Join(tmp, "first")); err != nil {
		t.Fatal(err)
	}
	if second := run(); !reflect.DeepEqual(second, first) {
		t.Fatalf("second -check returned %+v, want %+v", second, first)
	}
	if n := checks(); n != 0 {
		t.Fatalf("second -check ran %d type checks on an unchanged package, want 0", n)
	}
}
