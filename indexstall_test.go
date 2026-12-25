//go:build unix

package goplz

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestExecIndexer verifies that ExecIndexer starts the real index worker
// binary and returns the package index it computes.
func TestExecIndexer(t *testing.T) {
	env := testEnv(t)
	exe := filepath.Join(t.TempDir(), "goplz")
	cmd := exec.Command("go", "build", "-o", exe, "./cmd/goplz")
	cmd.Env = env
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/goplz: %v\n%s", err, b)
	}
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"p/p.go": "package p\n\nfunc Hello() int { return 42 }\n",
	})
	file := filepath.Join(dir, "p", "p.go")
	const pkg = "example.com/m/p"
	run := ExecIndexer([]string{exe, "-index"})
	idxs, err := run(IndexRequest{
		Env: env,
		Pkgs: []*pkgMeta{{
			ID: pkg, Path: pkg, Name: "p", Dir: filepath.Dir(file),
			Files: []string{file}, Root: dir, GoVersion: "go1.22",
		}},
	})
	if err != nil {
		t.Fatalf("ExecIndexer failed: %v", err)
	}
	if len(idxs) != 1 || idxs[0].Package != pkg {
		t.Fatalf("got %d indexes (%+v), want 1 for %s", len(idxs), idxs, pkg)
	}
	if !slices.ContainsFunc(idxs[0].Syms, func(s symRec) bool { return s.Name == "Hello" }) {
		t.Errorf("index symbols missing Hello: %+v", idxs[0].Syms)
	}
	if len(idxs[0].Refs["example.com/m/p Hello"]) == 0 {
		t.Errorf("index refs missing Hello declaration: %+v", idxs[0].Refs)
	}
}

// An index worker that writes nothing is stopped: a session waited on a
// hung worker for good before.
func TestIndexWorkerStall(t *testing.T) {
	old := indexStall
	indexStall = time.Second
	defer func() { indexStall = old }()
	marker := filepath.Join(t.TempDir(), "started")
	run := ExecIndexer([]string{"sh", "-c", `touch "$1"; sleep 120`, "_", marker})
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := run(IndexRequest{})
		done <- err
	}()
	select {
	case err := <-done:
		d := time.Since(start)
		if err == nil {
			t.Fatal("a stopped worker gave no error")
		}
		if _, serr := os.Stat(marker); serr != nil {
			t.Errorf("index worker never started (marker missing: %v); err=%v", serr, err)
		}
		if d < indexStall {
			t.Errorf("worker ended after %v, before indexStall (%v); err=%v", d, indexStall, err)
		}
		if d > 20*time.Second {
			t.Errorf("the worker stopped after %v", d)
		}
		var exitErr *exec.ExitError
		if !strings.Contains(err.Error(), "index worker:") || !errors.As(err, &exitErr) {
			t.Errorf("error %q did not come from an ended index worker process", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("a worker that writes nothing was not stopped")
	}
}
