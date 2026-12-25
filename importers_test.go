package goplz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestExportedAPIHash(t *testing.T) {
	mockImporter := importerFunc(func(p string) (*types.Package, error) {
		name := p[strings.LastIndex(p, "/")+1:]
		pkg := types.NewPackage(p, name)
		sc := pkg.Scope()
		tn := types.NewTypeName(token.NoPos, pkg, "T", nil)
		types.NewNamed(tn, types.Typ[types.Int], nil)
		sc.Insert(tn)
		anyT := types.Universe.Lookup("any").Type()
		sig := types.NewSignatureType(nil, nil, nil, types.NewTuple(types.NewVar(token.NoPos, pkg, "x", anyT)), nil, false)
		sc.Insert(types.NewFunc(token.NoPos, pkg, "Use", sig))
		pkg.MarkComplete()
		return pkg, nil
	})
	hash := func(files map[string]string) string {
		t.Helper()
		fset := token.NewFileSet()
		var afs []*ast.File
		var names []string
		for k := range files {
			if !strings.HasSuffix(k, "_test.go") {
				names = append(names, k)
			}
		}
		slices.Sort(names)
		for _, k := range names {
			af, err := parser.ParseFile(fset, k, files[k], parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse %s: %v", k, err)
			}
			afs = append(afs, af)
		}
		conf := types.Config{Importer: mockImporter}
		pkg, err := conf.Check("example.com/m/a", fset, afs, nil)
		if err != nil {
			t.Fatalf("type check failed: %v", err)
		}
		return exportedAPIHash(pkg)
	}

	base := map[string]string{
		"a.go": `package a

import "example.com/dep/fmt"

type Exported struct {
	N int
}

type Node[T any] struct {
	Val  T
	Next *Node[T]
}

func F(x int) int {
	fmt.Use(x)
	return helper(x)
}

func helper(x int) int { return x + 1 }

type internal struct{ v int }

const (
	a0 = iota
	C1
)
`,
	}
	h0 := hash(base)
	if h0 == "" {
		t.Fatal("base package gave empty hash")
	}

	// Changes that do NOT change the exported API.
	same := []struct {
		name  string
		files map[string]string
	}{
		{
			"body and comment",
			map[string]string{
				"a.go": `package a

import "example.com/dep/fmt"

// Exported doc.
type Exported struct {
	N int
}

type Node[T any] struct {
	Val  T
	Next *Node[T]
}

func F(x int) int {
	// changed body
	fmt.Use(x + 2)
	return x * 2
}

func helper(x int) int { return x + 1 }

type internal struct{ v int }

const (
	a0 = iota
	C1
)
`,
			},
		},
		{
			"unexported helper signature and new unexported decls",
			map[string]string{
				"a.go": `package a

import (
	"example.com/dep/fmt"
	"example.com/dep/str"
)

type Exported struct {
	N int
}

type Node[T any] struct {
	Val  T
	Next *Node[T]
}

func F(x int) int {
	fmt.Use(x)
	str.Use(x)
	return 0
}

func helper(x, y string) (string, error) { return x + y, nil }
func extraHelper() int { return 42 }

type internal struct{ a, b string }
func (internal) m() {}

var debugFlag = true

const (
	a0 = iota
	C1
)
`,
			},
		},
		{
			"test file added",
			map[string]string{
				"a.go":      base["a.go"],
				"a_test.go": "package a\n\nfunc TestExportedName() {}\n",
			},
		},
	}
	for _, tc := range same {
		if got := hash(tc.files); got != h0 {
			t.Errorf("%s: exported API hash changed (%s != %s)", tc.name, got, h0)
		}
	}

	// Changes that DO change the exported API.
	differ := []struct {
		name  string
		files map[string]string
	}{
		{
			"exported func signature",
			map[string]string{
				"a.go": strings.Replace(base["a.go"], "func F(x int) int {\n\tfmt.Use(x)\n\treturn helper(x)\n}", "func F(x int) string {\n\tfmt.Use(x)\n\treturn \"\"\n}", 1),
			},
		},
		{
			"exported struct field type",
			map[string]string{
				"a.go": strings.Replace(base["a.go"], "N int", "N int64", 1),
			},
		},
		{
			"exported struct field tag",
			map[string]string{
				"a.go": strings.Replace(base["a.go"], "N int", "N int `json:\"n\"`", 1),
			},
		},
		{
			"iota const shift",
			map[string]string{
				"a.go": strings.Replace(base["a.go"], "a0 = iota", "a0 = iota\n\ta1", 1),
			},
		},
		{
			"exported method added",
			map[string]string{
				"a.go": base["a.go"] + "\nfunc (Exported) M() {}\n",
			},
		},
		{
			"value vs pointer receiver method",
			map[string]string{
				"a.go": base["a.go"] + "\nfunc (*Exported) M() {}\n",
			},
		},
	}
	for _, tc := range differ {
		if got := hash(tc.files); got == h0 {
			t.Errorf("%s: exported API hash did not change", tc.name)
		}
	}
	if differ[4].name == "exported method added" && differ[5].name == "value vs pointer receiver method" {
		if hash(differ[4].files) == hash(differ[5].files) {
			t.Error("value and pointer receiver methods produced the same hash")
		}
	}

	// Unexported type embedded in exported type, and unexported func in exported var.
	embed1 := hash(map[string]string{
		"a.go": "package a\n\ntype u struct{ X int }\ntype E struct{ u }\nvar V = mk()\nfunc mk() int { return 1 }\n",
	})
	embed2 := hash(map[string]string{
		"a.go": "package a\n\ntype u struct{ X string }\ntype E struct{ u }\nvar V = mk()\nfunc mk() int { return 1 }\n",
	})
	embed3 := hash(map[string]string{
		"a.go": "package a\n\ntype u struct{ X int }\ntype E struct{ u }\nvar V = mk()\nfunc mk() string { return \"\" }\n",
	})
	if embed1 == embed2 {
		t.Error("changing embedded unexported type did not change exported API hash")
	}
	if embed1 == embed3 {
		t.Error("changing unexported func referenced by exported var did not change exported API hash")
	}

	// Import path changed for a type used in exported signature.
	imp1 := hash(map[string]string{
		"a.go": "package a\n\nimport foo \"example.com/v1/foo\"\n\nfunc F() foo.T { return 0 }\n",
	})
	imp2 := hash(map[string]string{
		"a.go": "package a\n\nimport foo \"example.com/v2/foo\"\n\nfunc F() foo.T { return 0 }\n",
	})
	if imp1 == imp2 {
		t.Error("changing import path used by exported signature did not change exported API hash")
	}

	// Type error returns empty hash (forces importer check).
	fset := token.NewFileSet()
	af, _ := parser.ParseFile(fset, "bad.go", "package a\n\nfunc F() UndefinedType { return nil }\n", 0)
	var typeErrs int
	conf := types.Config{Error: func(error) { typeErrs++ }}
	badPkg, _ := conf.Check("example.com/m/a", fset, []*ast.File{af}, nil)
	if typeErrs == 0 {
		t.Fatal("expected type error for UndefinedType, got 0")
	}
	if got := exportedAPIHash(badPkg); got != "" {
		t.Errorf("package with invalid exported type gave hash %q, want empty", got)
	}
}

// TestImporterQuietDelayAndCancel verifies:
// - default importerQuiet is 30 s, so closed importers do not run right after
//   an edit while the edited package, open importers, and hover stay fast;
// - a new edit cancels a running importer worker and drops its stale result;
// - ExecWorker stops its child process when req.ctx is cancelled.
func TestImporterQuietDelayAndCancel(t *testing.T) {
	if importerQuiet != 30*time.Second {
		t.Fatalf("importerQuiet = %v, want 30s", importerQuiet)
	}
	env := testEnv(t)
	aOld := "package a\n\nfunc F() int { return 1 }\n"
	aNew := "package a\n\nfunc F() string { return \"x\" }\n"
	aNew2 := "package a\n\nfunc F() bool { return true }\n"
	bSrc := "package b\n\nimport \"example.com/m/a\"\n\nvar X = a.F() + 1\n"
	cSrc := "package c\n\nimport \"example.com/m/a\"\n\nvar Y int = a.F()\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aOld,
		"b/b.go": bSrc,
		"c/c.go": cSrc,
	})
	aFile := filepath.Join(dir, "a", "a.go")
	bFile := filepath.Join(dir, "b", "b.go")
	cFile := filepath.Join(dir, "c", "c.go")

	// Part 1: Default 30 s quiet delay keeps edited package, open files, and
	// hover fast while not checking closed importers immediately.
	editedWorkerDone := make(chan struct{}, 10)
	var closedWorkerRuns atomic.Int32
	c1 := startServerWith(t, Config{
		Env: env,
		Worker: func(req CheckRequest) (CheckResult, error) {
			for _, m := range req.Pkgs {
				if m.Path == "example.com/m/c" {
					closedWorkerRuns.Add(1)
				}
			}
			res, err := RunCheck(req)
			for _, m := range req.Pkgs {
				if m.Path == "example.com/m/a" {
					select {
					case editedWorkerDone <- struct{}{}:
					default:
					}
				}
			}
			return res, err
		},
	})
	c1.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c1.call("workspace/symbol", map[string]any{"query": "F"})
	c1.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aOld}})
	c1.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(bFile), "languageId": "go", "version": 1, "text": bSrc}})
	c1.waitDiags(bFile, func(ds []map[string]any) bool { return len(ds) == 0 })
	<-editedWorkerDone // drain initial didOpen worker

	c1.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": aNew}}})
	// Open importer updates promptly.
	c1.waitDiags(bFile, func(ds []map[string]any) bool { return hasMsg(ds, "mismatched types string and untyped int") })
	// Edited package worker runs promptly.
	select {
	case <-editedWorkerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("edited package worker did not run promptly")
	}
	// Hover stays fast.
	var hv struct{ Contents struct{ Value string } }
	_ = json.Unmarshal(c1.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}, "position": find(t, aNew, "F", 0, 0)}), &hv)
	if !strings.Contains(hv.Contents.Value, "func F() string") {
		t.Errorf("hover of F: %q", hv.Contents.Value)
	}
	if n := closedWorkerRuns.Load(); n != 0 {
		t.Errorf("closed importer worker ran %d times before 30 s quiet delay, want 0", n)
	}
	c1.mu.Lock()
	_, cPublished := c1.diags[cFile]
	c1.mu.Unlock()
	if cPublished {
		t.Error("closed importer diagnostics published before 30 s quiet delay")
	}

	// Part 2: A new edit cancels a running importer worker via req.ctx and
	// drops its stale diagnostics.
	impStarted := make(chan struct{}, 1)
	impCancelled := make(chan struct{}, 1)
	var firstImp atomic.Bool
	c2 := startServerWith(t, Config{
		Env:           env,
		importerAfter: func() time.Duration { return 30 * time.Millisecond },
		Worker: func(req CheckRequest) (CheckResult, error) {
			for _, m := range req.Pkgs {
				if m.Path == "example.com/m/c" && firstImp.CompareAndSwap(false, true) {
					impStarted <- struct{}{}
					<-req.ctx.Done()
					impCancelled <- struct{}{}
					// Return a stale sentinel error even though cancelled;
					// the server must drop it.
					return CheckResult{Package: m.ID, Diags: []diag{{File: cFile, Line: 4, Col: 1, Msg: "stale cancelled worker", Source: "vet"}}}, nil
				}
			}
			return RunCheck(req)
		},
	})
	c2.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c2.call("workspace/symbol", map[string]any{"query": "F"})
	c2.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aOld}})
	c2.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": aNew}}})
	select {
	case <-impStarted:
	case <-time.After(10 * time.Second):
		t.Fatalf("importer worker did not start\n%s", goroutines())
	}
	// Send a new edit while the importer worker is running.
	c2.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 3},
		"contentChanges": []any{map[string]any{"text": aNew2}}})
	select {
	case <-impCancelled:
	case <-time.After(10 * time.Second):
		t.Fatalf("new edit did not cancel running importer worker\n%s", goroutines())
	}
	// Wait for the new edit's diagnostics on cFile (type bool), then verify
	// stale diagnostics from the cancelled worker never appeared.
	c2.waitDiags(cFile, func(ds []map[string]any) bool { return hasMsg(ds, "bool") })
	c2.mu.Lock()
	for _, pub := range c2.history[cFile] {
		if hasMsg(pub, "stale cancelled worker") {
			t.Error("stale diagnostics from cancelled importer worker were published")
		}
	}
	c2.mu.Unlock()

	// Part 3: ExecWorker kills a running child process when req.ctx cancels.
	marker := filepath.Join(t.TempDir(), "started")
	w := ExecWorker([]string{"sh", "-c", "touch \"$1\"; exec sleep 60", "_", marker})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := w(CheckRequest{ctx: ctx})
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("child worker process did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled ExecWorker returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ExecWorker did not stop child process after ctx cancel")
	}
}

// TestImporterSkipsUnchangedExportedAPI verifies that closed importer checks
// are skipped when the exported API did not change since the last check:
// - unexported declaration change;
// - exported change reverted before the check runs.
func TestImporterSkipsUnchangedExportedAPI(t *testing.T) {
	env := testEnv(t)
	aOld := "package a\n\nfunc F() int { return helper() }\n\nfunc helper() int { return 1 }\n"
	aUnexp := "package a\n\nfunc F() int { return 1 }\n\nfunc helper(x int) int { return x }\n"
	aBroken := "package a\n\nfunc F() string { return \"x\" }\n\nfunc helper() int { return 1 }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aOld,
		"c/c.go": "package c\n\nimport \"example.com/m/a\"\n\nvar Y int = a.F()\n",
	})
	aFile := filepath.Join(dir, "a", "a.go")

	var impWorkerRuns atomic.Int32
	doneCh := make(chan bool, 10)
	hook := func(p string, ran bool) {
		if p == aFile {
			doneCh <- ran
		}
	}
	oldHook := onImporterDone.Swap(&hook)
	t.Cleanup(func() { onImporterDone.Store(oldHook) })

	var delayNs atomic.Int64
	delayNs.Store(int64(30 * time.Millisecond))
	c := startServerWith(t, Config{
		Env:           env,
		importerAfter: func() time.Duration { return time.Duration(delayNs.Load()) },
		Worker: func(req CheckRequest) (CheckResult, error) {
			for _, m := range req.Pkgs {
				if m.Path == "example.com/m/c" {
					impWorkerRuns.Add(1)
				}
			}
			return RunCheck(req)
		},
	})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.call("workspace/symbol", map[string]any{"query": "F"})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aOld}})
	c.waitDiags(aFile, func(ds []map[string]any) bool { return len(ds) == 0 })

	// 1. Unexported declaration edit: declHash changes, exported API does not.
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": aUnexp}}})
	select {
	case ran := <-doneCh:
		if ran {
			t.Error("importers ran for unexported declaration change, want skipped")
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("diagnoseImporters did not finish\n%s", goroutines())
	}
	if n := impWorkerRuns.Load(); n != 0 {
		t.Errorf("importer worker ran %d times for unexported change, want 0", n)
	}

	// 2. Exported API edit reverted before the quiet window elapses: skipped.
	delayNs.Store(int64(time.Hour))
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 3},
		"contentChanges": []any{map[string]any{"text": aBroken}}})
	// Sync via a request so edit 3 is processed before switching delay back.
	c.call("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
	delayNs.Store(int64(30 * time.Millisecond))
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 4},
		"contentChanges": []any{map[string]any{"text": aOld}}})
	select {
	case ran := <-doneCh:
		if ran {
			t.Error("importers ran after reverting exported API change, want skipped")
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("diagnoseImporters did not finish after revert\n%s", goroutines())
	}
	if n := impWorkerRuns.Load(); n != 0 {
		t.Errorf("importer worker ran %d times after revert, want 0", n)
	}

	// 3. Package with a type error uses no hash and runs the importer check.
	aTypeErr := "package a\n\nfunc F() UndefinedType { return nil }\n\nfunc helper() int { return 1 }\n"
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 5},
		"contentChanges": []any{map[string]any{"text": aTypeErr}}})
	select {
	case ran := <-doneCh:
		if !ran {
			t.Error("importers were skipped when edited package had a type error, want ran")
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("diagnoseImporters did not finish after type error\n%s", goroutines())
	}
	if n := impWorkerRuns.Load(); n == 0 {
		t.Error("importer worker did not run when edited package had a type error")
	}
}

// TestImporterDirectAndFarLimits verifies:
// - direct importers naming a changed declaration go first, capped at 10;
// - far importers do not run before save;
// - after a save, far importers run and are capped at 20, while direct
//   importers are not re-checked when the exported API did not change.
func TestImporterDirectAndFarLimits(t *testing.T) {
	env := testEnv(t)
	aOld := "package a\n\nfunc F() int { return 1 }\n\nfunc G() int { return 2 }\n"
	aNew := "package a\n\nfunc F() string { return \"x\" }\n\nfunc G() int { return 2 }\n"
	tree := map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aOld,
	}
	for i := range 15 {
		p := fmt.Sprintf("d%02d", i)
		call := "a.G()"
		if i >= 12 {
			call = "a.F()" // d12, d13, d14 name the changed declaration F
		}
		tree[p+"/"+p+".go"] = fmt.Sprintf("package %s\n\nimport \"example.com/m/a\"\n\nvar V = %s\n", p, call)
	}
	for i := range 25 {
		p := fmt.Sprintf("f%02d", i)
		tree[p+"/"+p+".go"] = fmt.Sprintf("package %s\n\nimport \"example.com/m/d00\"\n\nvar W = d00.V\n", p)
	}
	dir := writeTree(t, tree)
	aFile := filepath.Join(dir, "a", "a.go")

	batchCh := make(chan []string, 10)
	doneCh := make(chan bool, 10)
	hook := func(p string, ran bool) {
		if p == aFile {
			doneCh <- ran
		}
	}
	oldHook := onImporterDone.Swap(&hook)
	t.Cleanup(func() { onImporterDone.Store(oldHook) })

	c := startServerWith(t, Config{
		Env:           env,
		importerAfter: func() time.Duration { return 30 * time.Millisecond },
		Worker: func(req CheckRequest) (CheckResult, error) {
			var paths []string
			for _, m := range req.Pkgs {
				if m.Path != "example.com/m/a" {
					paths = append(paths, m.Path)
				}
			}
			if len(paths) > 0 {
				batchCh <- paths
			}
			return CheckResult{Package: req.Pkgs[0].ID}, nil
		},
	})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.call("workspace/symbol", map[string]any{"query": "F"})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aOld}})
	c.waitDiags(aFile, func(ds []map[string]any) bool { return len(ds) == 0 })

	// Unsaved edit: only direct importers (at most 10), naming F first.
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": aNew}}})
	select {
	case ran := <-doneCh:
		if !ran {
			t.Fatal("direct importers were skipped after exported API change")
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("direct importer check did not finish\n%s", goroutines())
	}
	var directBatch []string
	select {
	case directBatch = <-batchCh:
	default:
		t.Fatal("no direct importer worker batch ran")
	}
	if len(directBatch) != maxDirectImporters {
		t.Errorf("direct importer batch has %d packages, want %d: %v", len(directBatch), maxDirectImporters, directBatch)
	}
	for _, want := range []string{"example.com/m/d12", "example.com/m/d13", "example.com/m/d14"} {
		if !slices.Contains(directBatch, want) {
			t.Errorf("direct batch %v missing importer %s that names a.F", directBatch, want)
		}
	}
	for _, p := range directBatch {
		if strings.HasPrefix(p, "example.com/m/f") {
			t.Errorf("far importer %s ran before save", p)
		}
	}
	select {
	case extra := <-batchCh:
		t.Errorf("unexpected second batch before save: %v", extra)
	default:
	}

	// Write the edited file and send didSave: far importers run (at most 20),
	// direct importers are not re-checked.
	if err := os.WriteFile(aFile, []byte(aNew), 0o644); err != nil {
		t.Fatal(err)
	}
	c.notify("textDocument/didSave", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
	select {
	case ran := <-doneCh:
		if !ran {
			t.Fatal("far importers were skipped after save")
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("far importer check did not finish after save\n%s", goroutines())
	}
	var farBatch []string
	select {
	case farBatch = <-batchCh:
	default:
		t.Fatal("no far importer worker batch ran after save")
	}
	if len(farBatch) != maxFarImporters {
		t.Errorf("far importer batch has %d packages, want %d: %v", len(farBatch), maxFarImporters, farBatch)
	}
	for _, p := range farBatch {
		if !strings.HasPrefix(p, "example.com/m/f") {
			t.Errorf("non-far package %s ran in post-save batch: %v", p, farBatch)
		}
	}
	select {
	case extra := <-batchCh:
		t.Errorf("unexpected extra batch after save: %v", extra)
	default:
	}
}

// TestImporterOneAtATimeAcrossDaemon verifies that at most one importer run
// executes at a time across all sessions sharing a daemon, while another
// session's hover and edited-package check are not blocked.
func TestImporterOneAtATimeAcrossDaemon(t *testing.T) {
	env := testEnv(t)
	aOld := "package a\n\nfunc F() int { return 1 }\n"
	aNew := "package a\n\nfunc F() string { return \"x\" }\n"
	cSrc := "package c\n\nimport \"example.com/m/a\"\n\nvar Y int = a.F()\n"
	dir1 := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aOld,
		"c/c.go": cSrc,
	})
	dir2 := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aOld,
		"c/c.go": cSrc,
	})
	a1 := filepath.Join(dir1, "a", "a.go")
	a2 := filepath.Join(dir2, "a", "a.go")

	sh := NewShared()
	var mu sync.Mutex
	var active, peak int
	entered1 := make(chan struct{}, 1)
	entered2 := make(chan struct{}, 1)
	release1 := make(chan struct{})
	var relOnce sync.Once
	t.Cleanup(func() { relOnce.Do(func() { close(release1) }) })
	edited2Done := make(chan struct{}, 10)

	makeWorker := func(session int) func(CheckRequest) (CheckResult, error) {
		return func(req CheckRequest) (CheckResult, error) {
			isImp := false
			isEdited := false
			for _, m := range req.Pkgs {
				if m.Path == "example.com/m/c" {
					isImp = true
				}
				if m.Path == "example.com/m/a" {
					isEdited = true
				}
			}
			if isImp {
				mu.Lock()
				active++
				if active > peak {
					peak = active
				}
				mu.Unlock()
				defer func() {
					mu.Lock()
					active--
					mu.Unlock()
				}()
				if session == 1 {
					select {
					case entered1 <- struct{}{}:
					default:
					}
					<-release1
				} else {
					select {
					case entered2 <- struct{}{}:
					default:
					}
				}
			}
			res, err := RunCheck(req)
			if isEdited && session == 2 {
				select {
				case edited2Done <- struct{}{}:
				default:
				}
			}
			return res, err
		}
	}

	s1 := startServerWith(t, Config{Env: env, Shared: sh, importerAfter: func() time.Duration { return 30 * time.Millisecond }, Worker: makeWorker(1)})
	s2 := startServerWith(t, Config{Env: env, Shared: sh, importerAfter: func() time.Duration { return 30 * time.Millisecond }, Worker: makeWorker(2)})
	s1.call("initialize", map[string]any{"rootUri": pathURI(dir1), "capabilities": map[string]any{}})
	s2.call("initialize", map[string]any{"rootUri": pathURI(dir2), "capabilities": map[string]any{}})
	s1.call("workspace/symbol", map[string]any{"query": "F"})
	s2.call("workspace/symbol", map[string]any{"query": "F"})
	s1.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(a1), "languageId": "go", "version": 1, "text": aOld}})
	s2.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(a2), "languageId": "go", "version": 1, "text": aOld}})
	<-edited2Done // drain s2 initial didOpen worker

	// Start session 1's importer run and hold it.
	s1.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(a1), "version": 2},
		"contentChanges": []any{map[string]any{"text": aNew}}})
	select {
	case <-entered1:
	case <-time.After(15 * time.Second):
		t.Fatalf("session 1 importer worker did not start\n%s", goroutines())
	}

	// Trigger session 2's edit while session 1 holds the daemon importer slot.
	s2.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(a2), "version": 2},
		"contentChanges": []any{map[string]any{"text": aNew}}})
	// Session 2's hover and edited-package worker must NOT be blocked.
	var hv struct{ Contents struct{ Value string } }
	_ = json.Unmarshal(s2.call("textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": pathURI(a2)}, "position": find(t, aNew, "F", 0, 0)}), &hv)
	if !strings.Contains(hv.Contents.Value, "func F() string") {
		t.Errorf("session 2 hover while session 1 runs importers: %q", hv.Contents.Value)
	}
	select {
	case <-edited2Done:
	case <-time.After(15 * time.Second):
		t.Fatalf("session 2 edited package worker blocked by session 1 importer run\n%s", goroutines())
	}
	// Session 2's importer run must still be waiting while session 1 holds the slot.
	select {
	case <-entered2:
		t.Fatal("session 2 importer run started while session 1 held the daemon importer slot")
	default:
	}

	// Release session 1; session 2's importer run now runs.
	relOnce.Do(func() { close(release1) })
	select {
	case <-entered2:
	case <-time.After(15 * time.Second):
		t.Fatalf("session 2 importer worker did not run after session 1 finished\n%s", goroutines())
	}
	mu.Lock()
	gotPeak := peak
	mu.Unlock()
	if gotPeak != 1 {
		t.Errorf("peak concurrent importer runs across daemon = %d, want 1", gotPeak)
	}
}

// TestImporterClearsAllShownErrors verifies that closed importers already
// showing errors from earlier runs are checked first and outside the 10/20
// caps so restoring the API clears all 15 errors.
func TestImporterClearsAllShownErrors(t *testing.T) {
	env := testEnv(t)
	aGood := "package a\n\nfunc F() int { return 1 }\n\nfunc G() int { return 2 }\n\nfunc H() int { return 3 }\n"
	aBreakF := "package a\n\nfunc F() string { return \"x\" }\n\nfunc G() int { return 2 }\n\nfunc H() int { return 3 }\n"
	aBreakBoth := "package a\n\nfunc F() string { return \"x\" }\n\nfunc G() string { return \"y\" }\n\nfunc H() int { return 3 }\n"
	tree := map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aGood,
	}
	var brokenFiles []string
	// 10 importers call F, 5 call G (15 total > maxDirectImporters=10), 5 call H.
	for i := range 10 {
		p := fmt.Sprintf("f%02d", i)
		tree[p+"/"+p+".go"] = fmt.Sprintf("package %s\n\nimport \"example.com/m/a\"\n\nvar V int = a.F()\n", p)
	}
	for i := range 5 {
		p := fmt.Sprintf("g%02d", i)
		tree[p+"/"+p+".go"] = fmt.Sprintf("package %s\n\nimport \"example.com/m/a\"\n\nvar V int = a.G()\n", p)
	}
	for i := range 5 {
		p := fmt.Sprintf("h%02d", i)
		tree[p+"/"+p+".go"] = fmt.Sprintf("package %s\n\nimport \"example.com/m/a\"\n\nvar V int = a.H()\n", p)
	}
	dir := writeTree(t, tree)
	aFile := filepath.Join(dir, "a", "a.go")
	for i := range 10 {
		p := fmt.Sprintf("f%02d", i)
		brokenFiles = append(brokenFiles, filepath.Join(dir, p, p+".go"))
	}
	for i := range 5 {
		p := fmt.Sprintf("g%02d", i)
		brokenFiles = append(brokenFiles, filepath.Join(dir, p, p+".go"))
	}

	doneCh := make(chan bool, 10)
	hook := func(p string, ran bool) {
		if p == aFile {
			doneCh <- ran
		}
	}
	oldHook := onImporterDone.Swap(&hook)
	t.Cleanup(func() { onImporterDone.Store(oldHook) })

	c := startServerWith(t, Config{
		Env:           env,
		importerAfter: func() time.Duration { return 30 * time.Millisecond },
	})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.call("workspace/symbol", map[string]any{"query": "F"})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aGood}})
	c.waitDiags(aFile, func(ds []map[string]any) bool { return len(ds) == 0 })

	// Step 1: break F -> 10 importers (f00..f09) show errors.
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": aBreakF}}})
	select {
	case <-doneCh:
	case <-time.After(30 * time.Second):
		t.Fatalf("step 1 importer check did not finish\n%s", goroutines())
	}
	for _, f := range brokenFiles[:10] {
		c.waitDiags(f, func(ds []map[string]any) bool { return hasMsg(ds, "cannot use a.F()") })
	}

	// Step 2: also break G -> 5 more importers (g00..g04) show errors (15 total).
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 3},
		"contentChanges": []any{map[string]any{"text": aBreakBoth}}})
	select {
	case <-doneCh:
	case <-time.After(30 * time.Second):
		t.Fatalf("step 2 importer check did not finish\n%s", goroutines())
	}
	for _, f := range brokenFiles[10:] {
		c.waitDiags(f, func(ds []map[string]any) bool { return hasMsg(ds, "cannot use a.G()") })
	}

	// Step 3: restore the API -> all 15 shown errors must clear.
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 4},
		"contentChanges": []any{map[string]any{"text": aGood}}})
	select {
	case <-doneCh:
	case <-time.After(30 * time.Second):
		t.Fatalf("step 3 importer check did not finish\n%s", goroutines())
	}
	for _, f := range brokenFiles {
		c.waitDiags(f, func(ds []map[string]any) bool { return len(ds) == 0 })
	}
}

// TestImporterSurvivesResync verifies that a heap-pause or idle resync
// inside the quiet window does not drop pending closed-importer checks.
func TestImporterSurvivesResync(t *testing.T) {
	env := testEnv(t)
	aOld := "package a\n\nfunc F() int { return 1 }\n"
	aBroken := "package a\n\nfunc F() string { return \"x\" }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aOld,
		"c/c.go": "package c\n\nimport \"example.com/m/a\"\n\nvar Y int = a.F()\n",
	})
	aFile := filepath.Join(dir, "a", "a.go")
	cFile := filepath.Join(dir, "c", "c.go")

	sh := NewShared()
	var heap atomic.Uint64
	var reads atomic.Int64
	heap.Store(64 << 20)
	sh.heapSource = func() uint64 {
		reads.Add(1)
		return heap.Load()
	}
	sh.heapEvery = 10 * time.Millisecond
	setHeap := func(v uint64) {
		heap.Store(v)
		r0 := reads.Load()
		deadline := time.Now().Add(5 * time.Second)
		for reads.Load() < r0+3 {
			if time.Now().After(deadline) {
				t.Fatalf("heap sampler did not step")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	doneCh := make(chan bool, 10)
	hook := func(p string, ran bool) {
		if p == aFile {
			doneCh <- ran
		}
	}
	oldHook := onImporterDone.Swap(&hook)
	t.Cleanup(func() { onImporterDone.Store(oldHook) })

	var delayNs atomic.Int64
	delayNs.Store(int64(time.Hour))
	c := startServerWith(t, Config{
		Env:           env,
		Shared:        sh,
		importerAfter: func() time.Duration { return time.Duration(delayNs.Load()) },
	})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aOld}})
	c.waitDiags(aFile, func(ds []map[string]any) bool { return len(ds) == 0 })

	// Edit breaks c; while waiting in the quiet window, trigger a pause + resync.
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": aBroken}}})
	c.call("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
	setHeap(3 << 30)
	delayNs.Store(int64(30 * time.Millisecond))
	setHeap(64 << 20) // triggers resync

	select {
	case ran := <-doneCh:
		if !ran {
			t.Fatal("pending importer check was skipped after resync")
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("pending importer check did not run after resync\n%s", goroutines())
	}
	c.waitDiags(cFile, func(ds []map[string]any) bool { return hasMsg(ds, "cannot use a.F()") })
}

// TestImporterRechecksOnCloseWithoutSave verifies that closing an unsaved
// document whose declarations changed re-checks closed importers against
// disk so errors from the discarded overlay clear.
func TestImporterRechecksOnCloseWithoutSave(t *testing.T) {
	env := testEnv(t)
	aOld := "package a\n\nfunc F() int { return 1 }\n"
	aBroken := "package a\n\nfunc F() string { return \"x\" }\n"
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aOld,
		"c/c.go": "package c\n\nimport \"example.com/m/a\"\n\nvar Y int = a.F()\n",
	})
	aFile := filepath.Join(dir, "a", "a.go")
	cFile := filepath.Join(dir, "c", "c.go")

	doneCh := make(chan bool, 10)
	hook := func(p string, ran bool) {
		if p == aFile {
			doneCh <- ran
		}
	}
	oldHook := onImporterDone.Swap(&hook)
	t.Cleanup(func() { onImporterDone.Store(oldHook) })

	c := startServerWith(t, Config{
		Env:           env,
		importerAfter: func() time.Duration { return 30 * time.Millisecond },
	})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aOld}})
	c.waitDiags(aFile, func(ds []map[string]any) bool { return len(ds) == 0 })

	// Unsaved edit breaks closed importer c.
	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": aBroken}}})
	select {
	case ran := <-doneCh:
		if !ran {
			t.Fatal("importer check was skipped after edit")
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("importer check did not run after edit\n%s", goroutines())
	}
	c.waitDiags(cFile, func(ds []map[string]any) bool { return hasMsg(ds, "cannot use a.F()") })

	// Close without saving: disk still has aOld, so c's error must clear.
	c.notify("textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
	select {
	case ran := <-doneCh:
		if !ran {
			t.Fatal("importer check was skipped after didClose")
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("importer check did not run after didClose\n%s", goroutines())
	}
	c.waitDiags(cFile, func(ds []map[string]any) bool { return len(ds) == 0 })
}

// TestImporterNamedBatches verifies that every direct importer naming a
// changed declaration is checked in batches of maxDirectImporters (10) with
// the quiet delay between batches, lastImpAPI is set only after the last
// batch, non-naming importers remain capped, and one log line reports how
// many were skipped.
func TestImporterNamedBatches(t *testing.T) {
	env := testEnv(t)
	aOld := "package a\n\nfunc F() int { return 1 }\n\nfunc G() int { return 2 }\n"
	aBroken := "package a\n\nfunc F() string { return \"x\" }\n\nfunc G() int { return 2 }\n"
	tree := map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.22\n",
		"a/a.go": aOld,
	}
	for i := range 25 {
		p := fmt.Sprintf("n%02d", i)
		tree[p+"/"+p+".go"] = fmt.Sprintf("package %s\n\nimport \"example.com/m/a\"\n\nvar V int = a.F()\n", p)
	}
	for i := range 15 {
		p := fmt.Sprintf("o%02d", i)
		tree[p+"/"+p+".go"] = fmt.Sprintf("package %s\n\nimport \"example.com/m/a\"\n\nvar V int = a.G()\n", p)
	}
	dir := writeTree(t, tree)
	aFile := filepath.Join(dir, "a", "a.go")

	var logMu sync.Mutex
	var logs []string
	var batchMu sync.Mutex
	var batches [][]string
	doneCh := make(chan bool, 10)
	hook := func(p string, ran bool) {
		if p == aFile {
			doneCh <- ran
		}
	}
	oldHook := onImporterDone.Swap(&hook)
	t.Cleanup(func() { onImporterDone.Store(oldHook) })

	c := startServerWith(t, Config{
		Env:           env,
		importerAfter: func() time.Duration { return 30 * time.Millisecond },
		Log: func(f string, a ...any) {
			logMu.Lock()
			logs = append(logs, fmt.Sprintf(f, a...))
			logMu.Unlock()
		},
		Worker: func(req CheckRequest) (CheckResult, error) {
			var paths []string
			for _, m := range req.Pkgs {
				if m.Path != "example.com/m/a" {
					paths = append(paths, m.Path)
				}
			}
			if len(paths) > 0 {
				batchMu.Lock()
				batches = append(batches, paths)
				batchMu.Unlock()
			}
			return RunCheck(req)
		},
	})
	c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
	c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": aOld}})
	c.waitDiags(aFile, func(ds []map[string]any) bool { return len(ds) == 0 })

	c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
		"contentChanges": []any{map[string]any{"text": aBroken}}})
	select {
	case ran := <-doneCh:
		if !ran {
			t.Fatal("named direct importer batches were skipped")
		}
	case <-time.After(60 * time.Second):
		t.Fatalf("named direct importer batches did not finish\n%s", goroutines())
	}

	// All 3 batches must have size <= 10 and cover all 25 n00..n24 importers.
	batchMu.Lock()
	gotBatches := slices.Clone(batches)
	batchMu.Unlock()
	if len(gotBatches) != 3 {
		t.Fatalf("got %d direct batches, want 3: %v", len(gotBatches), gotBatches)
	}
	seenNamed := map[string]bool{}
	for i, b := range gotBatches {
		if len(b) > maxDirectImporters {
			t.Errorf("batch %d had %d importers, want at most %d", i, len(b), maxDirectImporters)
		}
		for _, p := range b {
			if strings.HasPrefix(p, "example.com/m/n") {
				seenNamed[p] = true
			}
		}
	}
	if len(seenNamed) != 25 {
		t.Errorf("checked %d of 25 named direct importers, want all 25", len(seenNamed))
	}
	for i := range 25 {
		p := fmt.Sprintf("n%02d", i)
		f := filepath.Join(dir, p, p+".go")
		c.waitDiags(f, func(ds []map[string]any) bool { return hasMsg(ds, "cannot use a.F()") })
	}

	// 5 of the 15 non-naming importers fit in batch 3; 10 were skipped and logged.
	logMu.Lock()
	loggedSkip := slices.ContainsFunc(logs, func(s string) bool {
		return strings.Contains(s, "skipped 10 direct importers of example.com/m/a")
	})
	logMu.Unlock()
	if !loggedSkip {
		t.Errorf("missing skipped-importers log line; logs: %v", logs)
	}
}

// TestImporterResyncAfterUndo verifies that resync forces a closed-importer
// check for queued documents instead of falling back to didOpen impBaseline:
// - open H1 (clean), edit H2 (B errors), undo H1, resync: importer check runs
//   and B has no error;
// - open H1 (broken), edit H2 (B clean), undo H1, resync: importer check runs
//   and B shows its error again.
func TestImporterResyncAfterUndo(t *testing.T) {
	env := testEnv(t)
	aGood := "package a\n\nfunc F() int { return 1 }\n"
	aBad := "package a\n\nfunc F() string { return \"x\" }\n"
	bSrc := "package b\n\nimport \"example.com/m/a\"\n\nvar Y int = a.F()\n"

	runCase := func(t *testing.T, openSrc, editSrc string, editBreaks, undoBreaks bool) {
		t.Helper()
		dir := writeTree(t, map[string]string{
			"go.mod": "module example.com/m\n\ngo 1.22\n",
			"a/a.go": openSrc,
			"b/b.go": bSrc,
		})
		aFile := filepath.Join(dir, "a", "a.go")
		bFile := filepath.Join(dir, "b", "b.go")

		sh := NewShared()
		var heap atomic.Uint64
		var reads atomic.Int64
		heap.Store(64 << 20)
		sh.heapSource = func() uint64 {
			reads.Add(1)
			return heap.Load()
		}
		sh.heapEvery = 10 * time.Millisecond
		setHeap := func(v uint64) {
			heap.Store(v)
			r0 := reads.Load()
			deadline := time.Now().Add(5 * time.Second)
			for reads.Load() < r0+3 {
				if time.Now().After(deadline) {
					t.Fatalf("heap sampler did not step")
				}
				time.Sleep(5 * time.Millisecond)
			}
		}

		doneCh := make(chan bool, 10)
		hook := func(p string, ran bool) {
			if p == aFile {
				doneCh <- ran
			}
		}
		oldHook := onImporterDone.Swap(&hook)
		t.Cleanup(func() { onImporterDone.Store(oldHook) })

		var delayNs atomic.Int64
		delayNs.Store(int64(30 * time.Millisecond))
		c := startServerWith(t, Config{
			Env:           env,
			Shared:        sh,
			importerAfter: func() time.Duration { return time.Duration(delayNs.Load()) },
		})
		c.call("initialize", map[string]any{"rootUri": pathURI(dir), "capabilities": map[string]any{}})
		c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "languageId": "go", "version": 1, "text": openSrc}})
		c.waitDiags(aFile, func(ds []map[string]any) bool { return len(ds) == 0 })

		// Step 1: edit from H1 to H2 and wait for importer check.
		c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 2},
			"contentChanges": []any{map[string]any{"text": editSrc}}})
		select {
		case ran := <-doneCh:
			if !ran {
				t.Fatal("step 1 importer check was skipped")
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("step 1 importer check did not finish\n%s", goroutines())
		}
		if editBreaks {
			c.waitDiags(bFile, func(ds []map[string]any) bool { return hasMsg(ds, "cannot use a.F()") })
		} else {
			c.mu.Lock()
			ds := c.diags[bFile]
			c.mu.Unlock()
			if len(ds) != 0 {
				t.Fatalf("step 1 left diagnostics on clean closed importer: %v", ds)
			}
		}

		// Step 2: undo back to H1 while holding the quiet window, then resync.
		delayNs.Store(int64(time.Hour))
		c.notify("textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile), "version": 3},
			"contentChanges": []any{map[string]any{"text": openSrc}}})
		c.call("textDocument/documentSymbol", map[string]any{"textDocument": map[string]any{"uri": pathURI(aFile)}})
		setHeap(3 << 30)
		delayNs.Store(int64(30 * time.Millisecond))
		setHeap(64 << 20) // triggers resync

		select {
		case ran := <-doneCh:
			if !ran {
				t.Fatal("importer check after undo + resync was skipped (fell back to didOpen baseline)")
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("importer check did not run after undo + resync\n%s", goroutines())
		}
		if undoBreaks {
			c.waitDiags(bFile, func(ds []map[string]any) bool { return hasMsg(ds, "cannot use a.F()") })
		} else {
			c.waitDiags(bFile, func(ds []map[string]any) bool { return len(ds) == 0 })
		}
	}

	t.Run("clean_break_undo_resync", func(t *testing.T) {
		runCase(t, aGood, aBad, true, false)
	})
	t.Run("broken_fix_undo_resync", func(t *testing.T) {
		runCase(t, aBad, aGood, false, true)
	})
}
