package goplz

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestManifest(t *testing.T) {
	env := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := writeTree(t, map[string]string{
		"go.mod":      "module example.com/m\n\ngo 1.22\n",
		"a/a.go":      "package a\n\nfunc A() int { return 1 }\n",
		"b/b.go":      "package b\n\nimport \"example.com/m/a\"\n\nfunc B() int { return a.A() }\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) { B() }\n",
	})
	dir = realDir(dir) // the server works on resolved paths
	g, err := loadGraph(env, dir, "")
	if err != nil {
		t.Fatal(err)
	}
	h := &hasher{files: map[string]fileHash{}}
	ek := envKey(env)
	if err := newManifest(g, ek, h).save(); err != nil {
		t.Fatal(err)
	}
	load := func() *manifest {
		t.Helper()
		m := loadManifest(dir, ek)
		if m == nil {
			t.Fatal("no manifest")
		}
		return m
	}
	m := load()
	if ok, changed := m.valid(h); !ok || changed {
		t.Fatalf("fresh manifest: valid %v changed %v", ok, changed)
	}
	g2 := m.graph()
	if !slices.Equal(slices.Sorted(mapKeys(g.pkgs)), slices.Sorted(mapKeys(g2.pkgs))) {
		t.Errorf("packages differ: %v and %v", slices.Sorted(mapKeys(g.pkgs)), slices.Sorted(mapKeys(g2.pkgs)))
	}
	bFile := filepath.Join(dir, "b", "b.go")
	if mt := metaFromGraph(g2, bFile); mt == nil || mt.ID != "example.com/m/b" {
		t.Errorf("variant of b.go: %+v", mt)
	}
	if mt := metaFromGraph(g2, filepath.Join(dir, "b", "b_test.go")); mt == nil || mt.ID != "example.com/m/b [example.com/m/b.test]" {
		t.Errorf("variant of b_test.go: %+v", mt)
	}

	later := func(p string) {
		t.Helper()
		ts := time.Now().Add(time.Duration(len(p)) * time.Second)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, text string) {
		t.Helper()
		p := filepath.Join(dir, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		later(p)
	}

	// A body edit keeps the graph.
	write("a/a.go", "package a\n\nfunc A() int { return 2 }\n")
	if ok, changed := m.valid(h); !ok || !changed {
		t.Errorf("after a body edit: valid %v changed %v", ok, changed)
	}
	// An unsaved document with a new import does not.
	if m.headsMatch(map[string][]byte{bFile: []byte("package b\n\nimport \"fmt\"\n\nvar _ = fmt.Sprint\n")}) {
		t.Error("an unsaved import change kept the graph")
	}
	for name, change := range map[string]func(){
		"import":    func() { write("b/b.go", "package b\n\nimport \"fmt\"\n\nfunc B() string { return fmt.Sprint(1) }\n") },
		"build tag": func() { write("a/a.go", "//go:build linux\n\npackage a\n\nfunc A() int { return 2 }\n") },
		"new file":  func() { write("a/a2.go", "package a\n") },
		"new dir":   func() { write("c/c.go", "package c\n") },
		"go.mod":    func() { write("go.mod", "module example.com/m\n\ngo 1.23\n") },
		"go.sum":    func() { write("go.sum", "") },
		"removed":   func() { _ = os.Remove(filepath.Join(dir, "b", "b_test.go")); later(filepath.Join(dir, "b")) },
	} {
		snapshot := load()
		change()
		if ok, _ := snapshot.valid(h); ok {
			t.Errorf("%s: the manifest is still valid", name)
		}
		// Back to a valid manifest for the next case.
		g, err := loadGraph(env, dir, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := newManifest(g, ek, h).save(); err != nil {
			t.Fatal(err)
		}
	}
}

func mapKeys[K comparable, V any](m map[K]V) func(func(K) bool) {
	return func(yield func(K) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}
